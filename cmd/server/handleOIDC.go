package main

import (
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
	"velm/internal/db"
	"velm/internal/oidc"
	"velm/internal/security"
)

// Session keys for one authorisation attempt. They live in the pre-login
// session cookie, which is signed and encrypted, so a third party cannot read
// the nonce or verifier, and cannot forge a state it did not generate.
const (
	sessOIDCState    = "oidc_state"
	sessOIDCNonce    = "oidc_nonce"
	sessOIDCVerifier = "oidc_verifier"
	sessOIDCSlug     = "oidc_slug"
	sessOIDCNext     = "oidc_next"
	sessOIDCLink     = "oidc_link"
	sessOIDCStarted  = "oidc_started"
)

// oidcFlowMaxAge bounds how long a started sign-in may take. It matches the
// window a user plausibly sits on a provider's consent screen; a callback
// arriving later is treated as a fresh attempt rather than trusted.
const oidcFlowMaxAge = 10 * time.Minute

var oidcClient = oidc.NewClient()

// externalBaseURL is the origin the browser sees, used to build the redirect
// URI that must match what the operator registered at the provider.
//
// An explicit override exists because this runs behind a proxy on Railway where
// r.Host and the scheme can disagree with the public address; guessing wrong
// produces redirect_uri_mismatch at the provider, which is the single most
// common way this flow fails to configure.
func externalBaseURL(r *http.Request) string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("VELM_PUBLIC_BASE_URL")), "/"); v != "" {
		return v
	}
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	}
	return scheme + "://" + r.Host
}

func oidcRedirectURL(r *http.Request, slug string) string {
	return externalBaseURL(r) + "/auth/oidc/" + slug + "/callback"
}

// loadOIDCProvider returns a provider that is enabled and fully configured, or
// nil. Every failure is deliberately indistinguishable from "no such provider":
// telling an anonymous visitor which providers exist but are misconfigured is
// free reconnaissance.
func loadOIDCProvider(r *http.Request, slug string) *db.AuthProvider {
	provider, err := db.GetAuthProvider(r.Context(), slug)
	if err != nil || provider == nil || !provider.Enabled {
		return nil
	}
	if strings.TrimSpace(provider.ClientID) == "" || !provider.HasSecret {
		log.Printf("oidc: provider %q is enabled but has no client id or secret; refusing to start", slug)
		return nil
	}
	// Apple has no secret string to paste: the secret column holds the .p8
	// private key and the two identifiers are required alongside it. A
	// missing one produces a valid-looking flow that dies at the exchange, so
	// refuse before the redirect instead.
	if provider.Kind == db.AuthProviderKindApple &&
		(strings.TrimSpace(provider.AppleTeamID) == "" || strings.TrimSpace(provider.AppleKeyID) == "") {
		log.Printf("oidc: apple provider %q has no team id or key id; refusing to start", slug)
		return nil
	}
	return provider
}

func providerScopes(p *db.AuthProvider) []string {
	if strings.TrimSpace(p.Scopes) == "" {
		return []string{"openid", "email", "profile"}
	}
	return strings.Fields(p.Scopes)
}

// oidcConfigFor builds the one-shot client configuration for a provider.
//
// The two provider kinds differ in exactly one place: where the client secret
// comes from. An OIDC provider has a stored string, decrypted on use. Apple has
// none — its secret is a short-lived JWT signed with the .p8 in the same column,
// so it is minted inside ClientSecretFunc at the moment of the exchange and
// never held longer than that call.
func oidcConfigFor(r *http.Request, provider *db.AuthProvider) (oidc.Config, error) {
	cfg := oidc.Config{
		ClientID:    provider.ClientID,
		RedirectURL: oidcRedirectURL(r, provider.Slug),
		Scopes:      providerScopes(provider),
	}
	if provider.Kind != db.AuthProviderKindApple {
		cipher, err := security.SharedSecretCipher()
		if err != nil {
			return cfg, err
		}
		enc, err := db.GetAuthProviderSecret(r.Context(), provider.Slug)
		if err != nil {
			return cfg, err
		}
		secret, err := cipher.Decrypt(enc)
		if err != nil {
			return cfg, err
		}
		cfg.ClientSecret = secret
		return cfg, nil
	}

	// Apple returns the code as a cross-site POST, so the callback must read
	// the body — and the state check in the callback is what makes that safe.
	cfg.ResponseMode = "form_post"
	ctx := r.Context()
	slug, teamID, keyID, clientID := provider.Slug, provider.AppleTeamID, provider.AppleKeyID, provider.ClientID
	cfg.ClientSecretFunc = func() (string, error) {
		cipher, err := security.SharedSecretCipher()
		if err != nil {
			return "", err
		}
		enc, err := db.GetAuthProviderSecret(ctx, slug)
		if err != nil {
			return "", err
		}
		pem, err := cipher.Decrypt(enc)
		if err != nil {
			return "", err
		}
		key, err := oidc.ParseApplePrivateKey([]byte(pem))
		if err != nil {
			return "", err
		}
		return oidc.AppleClientSecret(teamID, keyID, clientID, key, time.Now())
	}
	return cfg, nil
}

// handleOIDCStart begins an authorisation-code flow.
func handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	provider := loadOIDCProvider(r, slug)
	if provider == nil {
		http.NotFound(w, r)
		return
	}

	meta, err := oidcClient.Discover(r.Context(), provider.Issuer)
	if err != nil {
		log.Printf("oidc: discovery for %q failed: %v", slug, err)
		http.Error(w, "This sign-in provider is unavailable right now.", http.StatusBadGateway)
		return
	}

	state, nonce, verifier, err := oidc.StateNonceVerifier()
	if err != nil {
		http.Error(w, "Could not start sign-in", http.StatusInternalServerError)
		return
	}

	// An authenticated user asking to link gets a link flow, not a login flow:
	// the callback then attaches the identity to the current account instead of
	// logging anybody in.
	link := r.URL.Query().Get("link") == "1"
	if link && !isAuthenticatedSession(r) {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}

	session, _ := store.Get(r, "mysession")
	session.Values[sessOIDCState] = state
	session.Values[sessOIDCNonce] = nonce
	session.Values[sessOIDCVerifier] = verifier
	session.Values[sessOIDCSlug] = slug
	session.Values[sessOIDCNext] = sanitizeLoginNext(r.URL.Query().Get("next"))
	session.Values[sessOIDCLink] = link
	session.Values[sessOIDCStarted] = time.Now().Unix()
	if err := session.Save(r, w); err != nil {
		http.Error(w, "Could not start sign-in", http.StatusInternalServerError)
		return
	}

	cfg, err := oidcConfigFor(r, provider)
	if err != nil {
		log.Printf("oidc: building config for %q failed: %v", slug, err)
		http.Error(w, "This sign-in provider is misconfigured.", http.StatusInternalServerError)
		return
	}
	url, err := oidcClient.AuthCodeURL(meta, cfg, state, nonce, verifier, "")
	if err != nil {
		log.Printf("oidc: building authorisation URL for %q failed: %v", slug, err)
		http.Error(w, "This sign-in provider is misconfigured.", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, url, http.StatusFound)
}

// handleOIDCCallback finishes the flow: validate state, exchange the code,
// verify the id_token, then resolve the identity to an account.
func handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")

	session, _ := store.Get(r, "mysession")
	storedState := stringValue(session.Values[sessOIDCState])
	storedSlug := stringValue(session.Values[sessOIDCSlug])
	nonce := stringValue(session.Values[sessOIDCNonce])
	verifier := stringValue(session.Values[sessOIDCVerifier])
	started, _ := session.Values[sessOIDCStarted].(int64)
	link, _ := session.Values[sessOIDCLink].(bool)
	next := sanitizeLoginNext(stringValue(session.Values[sessOIDCNext]))

	// One attempt per started flow: clear the values whatever happens, so a
	// replayed callback with the same state cannot be reused.
	for _, k := range []string{sessOIDCState, sessOIDCNonce, sessOIDCVerifier, sessOIDCSlug, sessOIDCNext, sessOIDCLink, sessOIDCStarted} {
		delete(session.Values, k)
	}

	fail := func(reason string, status int) {
		_ = session.Save(r, w)
		log.Printf("oidc: callback for %q failed: %s", slug, reason)
		http.Error(w, "Sign-in could not be completed. Please try again.", status)
	}

	if storedState == "" || storedSlug != slug || time.Since(time.Unix(started, 0)) > oidcFlowMaxAge {
		fail("no live flow for this provider in the session (expired, replayed, or started elsewhere)", http.StatusBadRequest)
		return
	}
	if got := oidcCallbackParam(r, "state"); subtle.ConstantTimeCompare([]byte(got), []byte(storedState)) != 1 {
		fail("state mismatch", http.StatusBadRequest)
		return
	}
	// The provider reports user-facing problems (consent denied, account
	// disabled) by returning error= instead of a code.
	if provErr := oidcCallbackParam(r, "error"); provErr != "" {
		_ = session.Save(r, w)
		log.Printf("oidc: provider %q returned error %q: %s", slug, provErr, oidcCallbackParam(r, "error_description"))
		http.Redirect(w, r, "/login?error=provider", http.StatusFound)
		return
	}
	code := oidcCallbackParam(r, "code")
	if code == "" {
		fail("no authorisation code", http.StatusBadRequest)
		return
	}
	_ = session.Save(r, w)

	provider := loadOIDCProvider(r, slug)
	if provider == nil {
		http.NotFound(w, r)
		return
	}

	cfg, err := oidcConfigFor(r, provider)
	if err != nil {
		fail("building provider config: "+err.Error(), http.StatusInternalServerError)
		return
	}

	meta, err := oidcClient.Discover(r.Context(), provider.Issuer)
	if err != nil {
		fail("discovery failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	idToken, err := oidcClient.Exchange(r.Context(), meta, cfg, code, verifier)
	if err != nil {
		fail("token exchange failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	claims, err := oidcClient.VerifyIDToken(r.Context(), meta, cfg, idToken, nonce)
	if err != nil {
		fail("id_token verification failed: "+err.Error(), http.StatusUnauthorized)
		return
	}

	if link {
		resolveOIDCLink(w, r, provider, claims)
		return
	}
	resolveOIDCLogin(w, r, provider, claims, next)
}

// oidcCallbackParam reads a callback parameter from the query string or the
// request body.
//
// Most providers return the code in the query. Apple's response_mode=form_post
// makes it a cross-site POST with form-encoded fields instead, and reading only
// r.URL.Query() would see an empty code and report a confusing "no
// authorisation code". r.FormValue covers both; the state check below is what
// makes trusting a POSTed parameter safe.
func oidcCallbackParam(r *http.Request, name string) string {
	if v := r.FormValue(name); v != "" {
		return v
	}
	return r.URL.Query().Get(name)
}

// resolveOIDCLogon turns verified claims into a session, applying the linking
// rules that make this safe:
//
//  1. A known (issuer, subject) signs in. Nothing else about the token can
//     change which account that is.
//  2. An unknown identity is never attached to an existing account by email. If
//     a local account holds the address, the visitor is told to sign in with it
//     and link from Settings, so whoever controls the provider account cannot
//     take over a Velm account whose email merely matches.
//  3. Otherwise it is a new account, and therefore a signup: the signup switch
//     decides, with the same rules the password signup path will use.
func resolveOIDCLogin(w http.ResponseWriter, r *http.Request, provider *db.AuthProvider, claims *oidc.Claims, next string) {
	ctx := r.Context()

	if ident, err := db.FindIdentity(ctx, claims.Issuer, claims.Subject); err == nil {
		user, err := loadUserFromDB(ident.Email)
		if err != nil {
			// The identity outlived its user. Remove the orphan rather than
			// leave a row that resolves to nothing on every future login.
			_ = db.DeleteIdentity(ctx, ident.UserID, ident.ID)
			http.Error(w, "This sign-in is no longer linked to an account.", http.StatusForbidden)
			return
		}
		_ = db.TouchIdentityLogin(ctx, ident.ID)
		if claims.Email != "" && !strings.EqualFold(claims.Email, ident.Email) {
			_ = db.RefreshIdentityProfile(ctx, ident.ID, claims.Email, claims.EmailVerified)
		}
		finishOIDCSignIn(w, r, user, next, "login_success")
		return
	} else if !errors.Is(err, db.ErrIdentityNotFound) {
		log.Printf("oidc: identity lookup failed: %v", err)
		http.Error(w, "Sign-in could not be completed. Please try again.", http.StatusInternalServerError)
		return
	}

	settings, err := db.LoadAuthSettings(ctx)
	if err != nil {
		http.Error(w, "Sign-in could not be completed. Please try again.", http.StatusInternalServerError)
		return
	}

	exists, err := db.UserExistsByEmail(ctx, claims.Email)
	if err != nil {
		http.Error(w, "Sign-in could not be completed. Please try again.", http.StatusInternalServerError)
		return
	}
	if claims.Email != "" && exists {
		// Refuse rather than merge. The message has to be actionable, because
		// the visitor may well own both accounts.
		_ = db.LogSecurityEvent(ctx, "oidc_link_refused", "warn", "",
			r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
			map[string]any{"provider": provider.Slug, "reason": "email already registered"})
		http.Redirect(w, r, "/login?error=account_exists", http.StatusFound)
		return
	}

	if !settings.SignupEnabled {
		_ = db.LogSecurityEvent(ctx, "oidc_signup_refused", "warn", "",
			r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
			map[string]any{"provider": provider.Slug, "reason": "signup disabled"})
		http.Redirect(w, r, "/login?error=signup_disabled", http.StatusFound)
		return
	}
	if !emailDomainAllowed(settings, claims.Email) {
		http.Redirect(w, r, "/login?error=domain_not_allowed", http.StatusFound)
		return
	}
	if claims.Email == "" {
		// No address means no account: Velm users are identified by email in
		// every existing flow (reset, audit, member list).
		http.Redirect(w, r, "/login?error=no_email", http.StatusFound)
		return
	}

	created, err := db.CreateFederatedUser(ctx, claims.Email, claims.Name, settings.SignupDefaultRole)
	if err != nil {
		if errors.Is(err, db.ErrEmailAlreadyRegistered) {
			// Raced with another creation; same refusal as above.
			http.Redirect(w, r, "/login?error=account_exists", http.StatusFound)
			return
		}
		log.Printf("oidc: creating user failed: %v", err)
		http.Error(w, "Sign-in could not be completed. Please try again.", http.StatusInternalServerError)
		return
	}

	if _, err := db.CreateIdentity(ctx, created.ID, provider.Slug, claims.Issuer, claims.Subject,
		claims.Email, claims.EmailVerified); err != nil {
		// The account exists but the binding failed, so it is unreachable by
		// this provider. Clean it up rather than leave a user nobody can log in
		// as and nobody meant to create.
		_ = db.DeleteUserIdentities(ctx, created.ID)
		log.Printf("oidc: linking new identity failed: %v", err)
		http.Error(w, "Sign-in could not be completed. Please try again.", http.StatusInternalServerError)
		return
	}

	user, err := loadUserFromDB(created.Email)
	if err != nil {
		http.Error(w, "Sign-in could not be completed. Please try again.", http.StatusInternalServerError)
		return
	}
	finishOIDCSignIn(w, r, user, next, "signup_success")
}

// resolveOIDCLink attaches a provider identity to the account already signed in.
func resolveOIDCLink(w http.ResponseWriter, r *http.Request, provider *db.AuthProvider, claims *oidc.Claims) {
	ctx := r.Context()
	userID := sessionUserID(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if existing, err := db.FindIdentity(ctx, claims.Issuer, claims.Subject); err == nil {
		if existing.UserID != userID {
			http.Redirect(w, r, "/settings/security?error=identity_taken", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/settings/security?linked=1", http.StatusFound)
		return
	} else if !errors.Is(err, db.ErrIdentityNotFound) {
		http.Error(w, "Could not link this account.", http.StatusInternalServerError)
		return
	}
	if _, err := db.CreateIdentity(ctx, userID, provider.Slug, claims.Issuer, claims.Subject,
		claims.Email, claims.EmailVerified); err != nil {
		http.Redirect(w, r, "/settings/security?error=link_failed", http.StatusFound)
		return
	}
	_ = db.LogSecurityEvent(ctx, "identity_linked", "info", userID,
		r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
		map[string]any{"provider": provider.Slug})
	http.Redirect(w, r, "/settings/security?linked=1", http.StatusFound)
}

func finishOIDCSignIn(w http.ResponseWriter, r *http.Request, user User, next, event string) {
	if next == "/" {
		next = defaultAuthenticatedRoute(r.Context())
	}
	_ = db.LogSecurityEvent(r.Context(), event, "info", user.ID,
		r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(), nil)
	if err := issueAuthenticatedSession(w, r, user, next); err != nil {
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
	}
}

// emailDomainAllowed applies the registration allowlist. An empty list allows
// every domain; a non-empty one requires an exact domain match, so
// "evil-example.com" never satisfies "example.com".
func emailDomainAllowed(settings db.AuthSettings, email string) bool {
	if len(settings.SignupAllowedDomains) == 0 {
		return true
	}
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return false
	}
	domain := strings.ToLower(strings.TrimSpace(email[at+1:]))
	for _, allowed := range settings.SignupAllowedDomains {
		if strings.EqualFold(strings.TrimSpace(allowed), domain) {
			return true
		}
	}
	return false
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

// isAuthenticatedSession reports whether the request carries a live login,
// without touching the database. Used only to decide between a link flow and a
// login flow; the link handler re-checks the user id it actually acts on.
func isAuthenticatedSession(r *http.Request) bool {
	session, err := store.Get(r, "mysession")
	if err != nil {
		return false
	}
	authed, _ := session.Values["authenticated"].(bool)
	return authed && sessionUserID(r) != ""
}

func sessionUserID(r *http.Request) string {
	session, err := store.Get(r, "mysession")
	if err != nil {
		return ""
	}
	return stringValue(session.Values["user_id"])
}
