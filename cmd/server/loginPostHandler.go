package main

import (
	"context"
	"log"
	"net/http"
	"strings"
	"velm/internal/db"

	"golang.org/x/crypto/bcrypt"
)

func loginPostHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	err := r.ParseForm()
	if err != nil {
		http.Error(w, "Failed to parse form", http.StatusBadRequest)
		return
	}

	email := r.FormValue("email")
	password := r.FormValue("password")
	next := sanitizeLoginNext(strings.TrimSpace(r.FormValue("next")))
	user, err := loadUserFromDB(email)
	if err != nil {
		log.Printf("Login failed for %s: user lookup failed: %v", email, err)
		handleFailedLogin(w, r)
		return
	}

	var storedPassword string
	// COALESCE keeps a NULL password_hash from surfacing as a scan error: no
	// password set is a failed login, not a broken query.
	err = db.Pool.QueryRow(context.Background(), `
        SELECT COALESCE(password_hash, '') FROM _user WHERE email = $1
    `, email).Scan(&storedPassword)

	if err != nil {
		// Either no user or DB error — both mean bad login
		log.Printf("Login failed for %s: %v", email, err)
		handleFailedLogin(w, r)
		return
	}

	err = bcrypt.CompareHashAndPassword([]byte(storedPassword), []byte(password))
	if err == bcrypt.ErrHashTooShort || (err == bcrypt.ErrMismatchedHashAndPassword && !db.IsBcryptHash(storedPassword)) {
		// A value is stored but it is not a hash, so no password can ever
		// match it. Say so in the log: otherwise this looks like a normal
		// wrong-password and the account is effectively a dead end.
		log.Printf("Login failed for %s: stored password_hash is not a bcrypt hash; set a password for this user in the app", email)
	}
	if err == nil {
		if next == "/" {
			next = defaultAuthenticatedRoute(r.Context())
		}
		if err := issueAuthenticatedSession(w, r, user, next); err != nil {
			http.Error(w, "Failed to create session", http.StatusInternalServerError)
			return
		}
		return
	}

	// Password mismatch
	handleFailedLogin(w, r)
}
