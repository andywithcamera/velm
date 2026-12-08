package main

import (
	"net/http"
	"net/url"
	"strings"

	"velm/internal/db"
)

// oidcLoginRoutesAvailable guards the provider buttons on the login page. It is
// true now that /auth/oidc/{slug}/start and /callback are registered (#389); the
// constant stays so the page and the routes cannot drift: flipping it to false
// removes the buttons without touching the template.
const oidcLoginRoutesAvailable = true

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
	// Provider failures come back as ?error= codes rather than error bodies, so
	// a refresh does not repost anything and the message survives a redirect.
	// Each code maps to text that says what the visitor can do about it; a
	// generic "something went wrong" here is a dead end in a security flow.
	if msg := loginErrorMessage(r.URL.Query().Get("error")); msg != "" {
		data["Error"] = msg
	}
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

// loginErrorMessage turns a machine-readable login error code into text a
// visitor can act on. Unknown codes produce nothing rather than echoing input
// back into the page.
func loginErrorMessage(code string) string {
	switch code {
	case "provider":
		return "That sign-in was not completed. Try again, or use another method."
	case "account_exists":
		return "An account already exists for that email address. Sign in with your password, then link this provider under Settings \u2192 Security."
	case "signup_disabled":
		return "This instance is not accepting new accounts. Ask an administrator for an invitation."
	case "domain_not_allowed":
		return "Sign-up is limited to approved email domains. Ask an administrator for an invitation."
	case "no_email":
		return "That provider did not share an email address, which Velm needs to create an account."
	}
	return ""
}
