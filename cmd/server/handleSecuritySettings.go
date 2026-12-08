package main

import (
	"net/http"
	"strings"

	"velm/internal/auth"
	"velm/internal/db"
)

// Account security page (issue #389). Its job is to make the linking rule
// followable: Velm refuses to attach a provider to an existing account on the
// strength of an email address, so the only way for those users to get federated
// sign-in is to come here while signed in and link deliberately.

var securityStatusMessages = map[string]string{
	"linked":   "Sign-in method linked.",
	"unlinked": "Sign-in method removed.",
}

var securityErrorMessages = map[string]string{
	"identity_taken": "That provider account is already linked to a different Velm account.",
	"link_failed":    "That sign-in method could not be linked. Try again.",
	"last_method":    "This is the only way to sign in to this account, so it cannot be removed.",
	"not_found":      "That linked account was not found on your account.",
}

func handleSecuritySettingsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}

	identities, err := db.ListIdentitiesForUser(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load linked accounts", http.StatusInternalServerError)
		return
	}
	providers, err := db.ListEnabledAuthProviders(ctx)
	if err != nil {
		http.Error(w, "Failed to load identity providers", http.StatusInternalServerError)
		return
	}

	// Only offer a provider that is not already linked: a second link button for
	// the same provider would just fail with identity_taken.
	linked := map[string]bool{}
	for _, id := range identities {
		linked[id.ProviderSlug] = true
	}
	var linkable []db.AuthProvider
	for _, p := range providers {
		if !linked[p.Slug] {
			linkable = append(linkable, p)
		}
	}

	hasPassword, err := db.UserHasPassword(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load account state", http.StatusInternalServerError)
		return
	}

	data := newViewData(w, r, "/settings/security", "Security", "Account")
	data["View"] = "security-settings"
	data["Identities"] = identities
	data["LinkableProviders"] = linkable
	data["HasPassword"] = hasPassword
	data["StatusMessage"] = securityStatusMessages[strings.TrimSpace(r.URL.Query().Get("status"))]
	data["ErrorMessage"] = securityErrorMessages[strings.TrimSpace(r.URL.Query().Get("error"))]

	if err := templates.ExecuteTemplate(w, "layout.html", data); err != nil {
		http.Error(w, "Failed to render security view", http.StatusInternalServerError)
	}
}

func handleSecurityUnlink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	identityID := strings.TrimSpace(r.FormValue("identity_id"))
	if identityID == "" {
		http.Redirect(w, r, "/settings/security?error=not_found", http.StatusSeeOther)
		return
	}

	// Removing the last way in would lock the user out of their own account.
	// Password plus linked providers is the set of ways in; this refuses to
	// empty it.
	identities, err := db.ListIdentitiesForUser(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load linked accounts", http.StatusInternalServerError)
		return
	}
	hasPassword, err := db.UserHasPassword(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load account state", http.StatusInternalServerError)
		return
	}
	if !hasPassword && len(identities) <= 1 {
		http.Redirect(w, r, "/settings/security?error=last_method", http.StatusSeeOther)
		return
	}

	if err := db.DeleteIdentity(ctx, userID, identityID); err != nil {
		http.Error(w, "Could not remove that sign-in method", http.StatusInternalServerError)
		return
	}
	_ = db.LogSecurityEvent(ctx, "identity_unlinked", "info", userID,
		r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(), nil)
	http.Redirect(w, r, "/settings/security?status=unlinked", http.StatusSeeOther)
}
