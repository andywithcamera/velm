package main

import (
	"net/http"
	"net/url"
	"strings"

	"velm/internal/db"
)

// oidcLoginRoutesAvailable flips to true in the PR that registers
// /auth/oidc/{slug}/start and /callback (issue #389). Until then the login page
// must not render provider buttons: an enabled provider with no route behind
// it is a button that 404s, which reads as a broken instance rather than an
// unfinished feature.
const oidcLoginRoutesAvailable = false

func handleLoginPage(w http.ResponseWriter, r *http.Request) {
	data := newViewData(w, r, "/login", "Login", "Auth")
	data["View"] = "login"
	data["LoginNext"] = sanitizeLoginNext(strings.TrimSpace(r.URL.Query().Get("next")))

	// The login page is the one place settings must be read on every request:
	// an admin who turns password sign-in off expects it gone at the next
	// page load, not after a restart.
	settings, err := db.LoadAuthSettings(r.Context())
	if err != nil {
		http.Error(w, "Failed to load authentication settings", http.StatusInternalServerError)
		return
	}
	data["PasswordLoginEnabled"] = settings.PasswordLoginEnabled
	data["PasskeyLoginEnabled"] = settings.PasskeyLoginEnabled

	if oidcLoginRoutesAvailable {
		providers, err := db.ListEnabledAuthProviders(r.Context())
		if err != nil {
			http.Error(w, "Failed to load identity providers", http.StatusInternalServerError)
			return
		}
		data["LoginProviders"] = providers
	}

	// Otherwise, render the full page with the layout
	var renderErr = templates.ExecuteTemplate(w, "layout.html", data) // Render the layout with page content
	if renderErr != nil {
		http.Error(w, "Error rendering page", http.StatusInternalServerError)
	}
}

// sanitizeLoginNext accepts a post-login destination only when it is a local,
// absolute path. Anything with a host or scheme is dropped: an open redirect
// after sign-in is how a phished password gets handed to someone else's site.
func sanitizeLoginNext(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "/"
	}

	// Normalize backslashes because some clients treat "\" as "/".
	raw = strings.ReplaceAll(raw, "\\", "/")

	u, err := url.Parse(raw)
	if err != nil {
		return "/"
	}

	// Allow only local, relative redirects.
	if u.Hostname() != "" || u.Scheme != "" {
		return "/"
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "/"
	}

	safe := u.String()
	if safe == "/login" || strings.HasPrefix(safe, "/login?") {
		return "/"
	}
	return safe
}
