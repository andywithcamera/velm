package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"velm/internal/auth"
	"velm/internal/db"
)

// issueAuthenticatedSession replaces any pre-login cookie with a fresh
// authenticated session for user and sends the browser to next.
//
// Shared by the password login and the federated sign-in so there is exactly one
// definition of what an authenticated session contains; a second copy is how the
// two drift until one of them forgets session_version and breaks logout-everywhere.
func issueAuthenticatedSession(w http.ResponseWriter, r *http.Request, user User, next string) error {
	if err := writeAuthenticatedSession(w, r, user); err != nil {
		return err
	}

	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", next)
		return nil
	}
	http.Redirect(w, r, next, http.StatusFound)
	return nil
}

// writeAuthenticatedSession issues the cookie without deciding how the caller
// responds. Passkey sign-in answers with JSON (the browser drove the ceremony
// with fetch and navigates itself), so it needs the cookie and the redirect
// decision kept apart; the session contents still have exactly one definition.
func writeAuthenticatedSession(w http.ResponseWriter, r *http.Request, user User) error {
	ctx := context.Background()

	sessionVersion, err := db.GetOrInitUserSessionVersion(ctx, user.ID)
	if err != nil {
		return err
	}

	// Invalidate any pre-login cookie before issuing the authenticated one.
	oldSession, _ := store.Get(r, "mysession")
	oldSession.Options.MaxAge = -1
	_ = oldSession.Save(r, w)

	session, _ := store.New(r, "mysession")
	session.Options = store.Options
	session.Values["authenticated"] = true
	session.Values["user_id"] = user.ID
	session.Values["user_email"] = user.Email
	session.Values["user_name"] = user.Name
	session.Values["user_role"] = strings.ToLower(strings.TrimSpace(user.Role))
	session.Values["session_version"] = sessionVersion
	session.Values["csrf_token"] = base64.StdEncoding.EncodeToString(auth.GenerateRandomKey(32))
	return session.Save(r, w)
}
