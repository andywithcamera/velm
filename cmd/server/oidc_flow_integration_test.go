package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"velm/internal/db"
	"velm/internal/security"

	"github.com/golang-jwt/jwt/v5"
)

// fakeIdP is a minimal OpenID provider: discovery, authorisation, token and
// JWKS. It exists so the whole flow — discovery, redirect, PKCE, code exchange,
// id_token verification, identity resolution and session issue — runs for real
// against HTTP, without anybody's production credentials.
type fakeIdP struct {
	srv *httptest.Server
	key *rsa.PrivateKey

	mu     sync.Mutex
	codes  map[string]fakeCode
	issued int
}

type fakeCode struct {
	nonce       string
	challenge   string
	redirectURI string
	clientID    string
	email       string
	subject     string
	tenant      string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate idp key: %v", err)
	}
	f := &fakeIdP{key: key, codes: map[string]fakeCode{}}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, map[string]any{
			"issuer":                 f.srv.URL,
			"authorization_endpoint": f.srv.URL + "/auth",
			"token_endpoint":         f.srv.URL + "/token",
			"jwks_uri":               f.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(f.key.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes())
		writeFakeJSON(w, map[string]any{"keys": []map[string]any{
			{"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256", "n": n, "e": e},
		}})
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.issued++
		code := fmt.Sprintf("code-%d", f.issued)
		f.codes[code] = fakeCode{
			nonce:       q.Get("nonce"),
			challenge:   q.Get("code_challenge"),
			redirectURI: q.Get("redirect_uri"),
			clientID:    q.Get("client_id"),
			email:       "new.person@example.com",
			subject:     "subject-abc",
		}
		f.mu.Unlock()
		target, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			http.Error(w, "bad redirect_uri", http.StatusBadRequest)
			return
		}
		v := target.Query()
		v.Set("code", code)
		v.Set("state", q.Get("state"))
		target.RawQuery = v.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		fc, ok := f.codes[r.FormValue("code")]
		delete(f.codes, r.FormValue("code"))
		f.mu.Unlock()
		if !ok {
			writeFakeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		if r.FormValue("grant_type") != "authorization_code" {
			writeFakeJSON(w, map[string]any{"error": "unsupported_grant_type"})
			return
		}
		if r.FormValue("client_secret") == "" {
			writeFakeJSON(w, map[string]any{"error": "invalid_client"})
			return
		}
		// PKCE, for real: the challenge must be the S256 of the verifier sent.
		sum := sha256Of(r.FormValue("code_verifier"))
		if sum != fc.challenge {
			writeFakeJSON(w, map[string]any{"error": "invalid_grant", "error_description": "pkce mismatch"})
			return
		}
		iss := f.srv.URL
		if fc.tenant != "" {
			iss = f.srv.URL + "/" + fc.tenant + "/v2.0"
		}
		claims := jwt.MapClaims{
			"iss":            iss,
			"sub":            fc.subject,
			"aud":            fc.clientID,
			"exp":            time.Now().Add(5 * time.Minute).Unix(),
			"iat":            time.Now().Unix(),
			"nonce":          fc.nonce,
			"email":          fc.email,
			"email_verified": true,
			"name":           "New Person",
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "test-key"
		signed, err := tok.SignedString(f.key)
		if err != nil {
			http.Error(w, "sign", http.StatusInternalServerError)
			return
		}
		writeFakeJSON(w, map[string]any{"id_token": signed, "token_type": "Bearer", "expires_in": 300})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func writeFakeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func sha256Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// oidcTestProvider seeds an enabled provider pointed at the fake IdP, with its
// client id in _property and an encrypted secret, exactly as the admin page
// leaves it.
func oidcTestProvider(t *testing.T, ctx context.Context, f *fakeIdP, slug string) {
	t.Helper()
	t.Setenv("SECRET_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	cipher, err := security.NewSecretCipherFromEnv()
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	enc, err := cipher.Encrypt("fake-client-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `DELETE FROM _auth_provider WHERE slug = $1`, slug); err != nil {
		t.Fatalf("clean provider: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO _auth_provider (slug, kind, display_name, issuer, client_secret_enc, scopes, enabled, sort_order)
		VALUES ($1, 'oidc', 'Fake IdP', $2, $3, 'openid email profile', TRUE, 5)`, slug, f.srv.URL, enc); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO _property (key, value) VALUES ($1, 'fake-client-id')
		ON CONFLICT DO NOTHING`, db.AuthProviderClientIDPropertyKey(slug)); err != nil {
		t.Fatalf("seed client id: %v", err)
	}
	// The key may already exist from a previous run with the same value.
	if _, err := db.Pool.Exec(ctx, `UPDATE _property SET value = 'fake-client-id' WHERE key = $1`,
		db.AuthProviderClientIDPropertyKey(slug)); err != nil {
		t.Fatalf("update client id: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _auth_provider WHERE slug = $1`, slug)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _property WHERE key = $1`, db.AuthProviderClientIDPropertyKey(slug))
	})
}

func oidcMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/oidc/{slug}/start", handleOIDCStart)
	mux.HandleFunc("/auth/oidc/{slug}/callback", handleOIDCCallback)
	return mux
}

type oidcRun struct {
	final      *httptest.ResponseRecorder
	session    *http.Cookie
	redirected string
}

// runOIDCFlow drives start → provider → callback the way a browser would, using
// the session cookie the start handler issued.
func runOIDCFlow(t *testing.T, slug string, query string) oidcRun {
	t.Helper()
	mux := oidcMux()

	startURL := "/auth/oidc/" + slug + "/start"
	if query != "" {
		startURL += "?" + query
	}
	start := httptest.NewRequest(http.MethodGet, startURL, nil)
	start.Host = "velm.test"
	startRec := httptest.NewRecorder()
	mux.ServeHTTP(startRec, start)
	if startRec.Code != http.StatusFound {
		t.Fatalf("start returned %d, want 302 (body: %s)", startRec.Code, startRec.Body.String())
	}
	session := sessionCookieFrom(t, startRec)

	// Follow the redirect to the fake provider without letting the client chase
	// the redirect back to velm.test, which is not a real host.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(startRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("call provider: %v", err)
	}
	defer resp.Body.Close()
	back := resp.Header.Get("Location")
	if !strings.Contains(back, "/auth/oidc/"+slug+"/callback") {
		t.Fatalf("provider did not redirect back to the callback: %q", back)
	}

	cbURL, err := url.Parse(back)
	if err != nil {
		t.Fatalf("parse callback URL: %v", err)
	}
	cb := httptest.NewRequest(http.MethodGet, cbURL.RequestURI(), nil)
	cb.Host = "velm.test"
	cb.AddCookie(session)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, cb)
	return oidcRun{final: rec, session: session, redirected: rec.Header().Get("Location")}
}

func sessionCookieFrom(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	var found *http.Cookie
	// A response can carry two mysession cookies: the invalidated pre-login one
	// (MaxAge < 0) and the fresh authenticated one. The browser keeps the last,
	// so take the last too.
	for _, c := range rec.Result().Cookies() {
		if c.Name == "mysession" && c.MaxAge >= 0 {
			found = c
		}
	}
	if found == nil {
		t.Fatal("no live mysession cookie was issued")
	}
	return found
}

func TestOIDCSignupCreatesAccountAndSession(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-oidc-signup"
	oidcTestProvider(t, ctx, f, slug)

	if _, err := db.Pool.Exec(ctx, `DELETE FROM _user WHERE email = 'new.person@example.com'`); err != nil {
		t.Fatalf("clean user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user_identity WHERE provider_slug = $1`, slug)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user WHERE email = 'new.person@example.com'`)
	})

	// Signup must be open for a first-time federated visitor to become an account.
	settings, err := db.LoadAuthSettings(ctx)
	if err != nil {
		t.Fatalf("load settings: %v", err)
	}
	wasEnabled := settings.SignupEnabled
	settings.SignupEnabled = true
	if err := db.SaveAuthSettings(ctx, settings); err != nil {
		t.Fatalf("enable signup: %v", err)
	}
	t.Cleanup(func() {
		s, err := db.LoadAuthSettings(context.Background())
		if err == nil {
			s.SignupEnabled = wasEnabled
			_ = db.SaveAuthSettings(context.Background(), s)
		}
	})

	run := runOIDCFlow(t, slug, "")
	if run.final.Code != http.StatusFound {
		t.Fatalf("callback returned %d, want 302 (body: %s)", run.final.Code, run.final.Body.String())
	}
	if strings.Contains(run.redirected, "error=") {
		t.Fatalf("callback redirected with an error: %s", run.redirected)
	}

	var count int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM _user WHERE email = 'new.person@example.com'`).Scan(&count); err != nil {
		t.Fatalf("count user: %v", err)
	}
	if count != 1 {
		t.Fatalf("created %d users, want 1", count)
	}
	var identityUser string
	if err := db.Pool.QueryRow(ctx, `
		SELECT user_id::text FROM _user_identity WHERE provider_slug = $1 AND subject = 'subject-abc'`,
		slug).Scan(&identityUser); err != nil {
		t.Fatalf("identity row missing: %v", err)
	}
	if identityUser == "" {
		t.Fatal("identity row has no user")
	}

	if !sessionIsAuthenticated(t, run) {
		t.Fatal("the callback did not issue an authenticated session")
	}
}

// sessionIsAuthenticated re-reads the cookie the callback set and reports what
// the session holds. It uses the same cookie store the handlers use, so a
// session that only looks right in the recorder would fail here.
func sessionIsAuthenticated(t *testing.T, run oidcRun) bool {
	t.Helper()
	cookie := sessionCookieFrom(t, run.final)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	session, err := store.Get(req, "mysession")
	if err != nil {
		t.Fatalf("read session: %v", err)
	}
	authed, _ := session.Values["authenticated"].(bool)
	return authed
}

func TestOIDCRefusesFirstTimeLoginWhenSignupDisabled(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-oidc-nosignup"
	oidcTestProvider(t, ctx, f, slug)

	settings, err := db.LoadAuthSettings(ctx)
	if err != nil {
		t.Fatalf("load settings: %v", err)
	}
	wasEnabled := settings.SignupEnabled
	settings.SignupEnabled = false
	if err := db.SaveAuthSettings(ctx, settings); err != nil {
		t.Fatalf("disable signup: %v", err)
	}
	t.Cleanup(func() {
		s, err := db.LoadAuthSettings(context.Background())
		if err == nil {
			s.SignupEnabled = wasEnabled
			_ = db.SaveAuthSettings(context.Background(), s)
		}
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user_identity WHERE provider_slug = $1`, slug)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user WHERE email = 'new.person@example.com'`)
	})

	run := runOIDCFlow(t, slug, "")
	if !strings.Contains(run.redirected, "error=signup_disabled") {
		t.Fatalf("expected signup_disabled, got redirect %q", run.redirected)
	}
	var count int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM _user WHERE email = 'new.person@example.com'`).Scan(&count); err != nil {
		t.Fatalf("count user: %v", err)
	}
	if count != 0 {
		t.Fatalf("created %d users while signup was disabled", count)
	}
}

func TestOIDCRefusesToMergeIntoAnExistingPasswordAccount(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-oidc-existing"
	oidcTestProvider(t, ctx, f, slug)

	// A local account already holds the address the provider will assert.
	if _, err := db.Pool.Exec(ctx, `DELETE FROM _user WHERE email = 'new.person@example.com'`); err != nil {
		t.Fatalf("clean user: %v", err)
	}
	var userID string
	if err := db.Pool.QueryRow(ctx, `
		INSERT INTO _user (name, email, password_hash) VALUES ('Existing', 'new.person@example.com', 'x')
		RETURNING _id::text`).Scan(&userID); err != nil {
		t.Fatalf("seed local user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user_identity WHERE provider_slug = $1`, slug)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user WHERE _id = $1`, userID)
	})

	settings, err := db.LoadAuthSettings(ctx)
	if err != nil {
		t.Fatalf("load settings: %v", err)
	}
	wasEnabled := settings.SignupEnabled
	settings.SignupEnabled = true
	if err := db.SaveAuthSettings(ctx, settings); err != nil {
		t.Fatalf("enable signup: %v", err)
	}
	t.Cleanup(func() {
		s, err := db.LoadAuthSettings(context.Background())
		if err == nil {
			s.SignupEnabled = wasEnabled
			_ = db.SaveAuthSettings(context.Background(), s)
		}
	})

	run := runOIDCFlow(t, slug, "")
	if !strings.Contains(run.redirected, "error=account_exists") {
		t.Fatalf("expected account_exists refusal, got %q", run.redirected)
	}
	// The refusal must not have linked the provider account, and must not have
	// created a second user.
	var identities int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM _user_identity WHERE user_id = $1`, userID).Scan(&identities); err != nil {
		t.Fatalf("count identities: %v", err)
	}
	if identities != 0 {
		t.Fatalf("the provider account was linked to the existing user without consent (%d identities)", identities)
	}
	var users int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM _user WHERE email = 'new.person@example.com'`).Scan(&users); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if users != 1 {
		t.Fatalf("user count is %d, want 1", users)
	}
}

func TestOIDCCallbackRejectsAForgedState(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-oidc-state"
	oidcTestProvider(t, ctx, f, slug)

	mux := oidcMux()
	start := httptest.NewRequest(http.MethodGet, "/auth/oidc/"+slug+"/start", nil)
	start.Host = "velm.test"
	startRec := httptest.NewRecorder()
	mux.ServeHTTP(startRec, start)
	session := sessionCookieFrom(t, startRec)

	cb := httptest.NewRequest(http.MethodGet, "/auth/oidc/"+slug+"/callback?code=whatever&state=forged", nil)
	cb.Host = "velm.test"
	cb.AddCookie(session)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, cb)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("forged state returned %d, want 400", rec.Code)
	}
}

// TestLoginPageOffersEnabledProviders is the visible half of #389: an enabled,
// configured provider must appear as a button, and a disabled one must not
// appear even though its row exists.
func TestLoginPageOffersEnabledProviders(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	oidcTestProvider(t, ctx, f, "zz-oidc-loginpage")

	if _, err := db.Pool.Exec(ctx, `UPDATE _auth_provider SET enabled = FALSE WHERE slug = 'apple'`); err != nil {
		t.Fatalf("ensure apple disabled: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	handleLoginPage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login page returned %d", rec.Code)
	}
	page := rec.Body.String()
	if !strings.Contains(page, "/auth/oidc/zz-oidc-loginpage/start") {
		t.Error("the enabled provider is not offered on the login page")
	}
	if strings.Contains(page, "/auth/oidc/apple/start") {
		t.Error("a disabled provider is offered on the login page")
	}
}
