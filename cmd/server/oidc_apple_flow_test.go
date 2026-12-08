package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"velm/internal/db"
	"velm/internal/security"
)

// seedAppleProvider configures the seeded 'apple' row the way the admin page
// leaves it: client id and both identifiers as properties, the .p8 encrypted in
// the secret column, enabled.
func seedAppleProvider(t *testing.T, ctx context.Context, issuer, slug, teamID, keyID string) {
	t.Helper()
	t.Setenv("SECRET_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	cipher, err := security.NewSecretCipherFromEnv()
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	p8 := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	enc, err := cipher.Encrypt(p8)
	if err != nil {
		t.Fatalf("encrypt key: %v", err)
	}

	cleanup := func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _auth_provider WHERE slug = $1`, slug)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _property WHERE key = ANY($1)`, []string{
			db.AuthProviderClientIDPropertyKey(slug),
			db.AuthProviderTeamIDPropertyKey(slug),
			db.AuthProviderKeyIDPropertyKey(slug),
		})
	}
	cleanup()
	t.Cleanup(cleanup)

	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO _auth_provider (slug, kind, display_name, issuer, client_secret_enc, scopes, enabled, sort_order)
		VALUES ($1, 'apple', 'Apple', $2, $3, 'openid email name', TRUE, 30)`, slug, issuer, enc); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	for key, value := range map[string]string{
		db.AuthProviderClientIDPropertyKey(slug): "dev.velm.signin",
		db.AuthProviderTeamIDPropertyKey(slug):   teamID,
		db.AuthProviderKeyIDPropertyKey(slug):    keyID,
	} {
		if _, err := db.Pool.Exec(ctx, `INSERT INTO _property (key, value) VALUES ($1, $2)`, key, value); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}
}

func TestAppleStartAsksForFormPost(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-apple-start"
	seedAppleProvider(t, ctx, f.srv.URL, slug, "TEAM123456", "KEY7890123")

	start := httptest.NewRequest(http.MethodGet, "/auth/oidc/"+slug+"/start", nil)
	start.Host = "velm.test"
	rec := httptest.NewRecorder()
	oidcMux().ServeHTTP(rec, start)
	if rec.Code != http.StatusFound {
		t.Fatalf("start returned %d, want 302 (body: %s)", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	// Without form_post Apple refuses scopes=name/email, and the code arrives in
	// a body the rest of this code would never read.
	if got := loc.Query().Get("response_mode"); got != "form_post" {
		t.Fatalf("response_mode = %q, want form_post", got)
	}
}

func TestAppleStartRefusesWithoutIdentifiers(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-apple-incomplete"
	// A key and client id but no team id: everything looks configured until the
	// exchange, where Apple rejects the assertion. Refuse before the redirect.
	seedAppleProvider(t, ctx, f.srv.URL, slug, "", "KEY7890123")

	start := httptest.NewRequest(http.MethodGet, "/auth/oidc/"+slug+"/start", nil)
	start.Host = "velm.test"
	rec := httptest.NewRecorder()
	oidcMux().ServeHTTP(rec, start)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("start returned %d, want 404 (an incomplete provider must not start a flow)", rec.Code)
	}
}

// TestAppleSignInCompletesViaFormPost drives the whole Apple flow: start, the
// provider, then the callback as a cross-site POST carrying the code in the body.
//
// The fake provider refuses a request with no client_secret, so this only passes
// if Velm really minted and sent the signed ES256 assertion — the part of Apple
// that differs from every other provider.
func TestAppleSignInCompletesViaFormPost(t *testing.T) {
	ctx := taskDefinitionsTestDB(t)
	f := newFakeIdP(t)
	slug := "zz-apple-flow"
	seedAppleProvider(t, ctx, f.srv.URL, slug, "TEAM123456", "KEY7890123")

	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user_identity WHERE provider_slug = $1`, slug)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user WHERE email = 'new.person@example.com'`)
	})
	_, _ = db.Pool.Exec(ctx, `DELETE FROM _user WHERE email = 'new.person@example.com'`)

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

	mux := oidcMux()
	start := httptest.NewRequest(http.MethodGet, "/auth/oidc/"+slug+"/start", nil)
	start.Host = "velm.test"
	startRec := httptest.NewRecorder()
	mux.ServeHTTP(startRec, start)
	if startRec.Code != http.StatusFound {
		t.Fatalf("start returned %d", startRec.Code)
	}
	session := sessionCookieFrom(t, startRec)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(startRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("call provider: %v", err)
	}
	defer resp.Body.Close()
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback URL: %v", err)
	}

	// The difference under test: the callback parameters are in the POST body,
	// not the query string.
	form := url.Values{
		"code":  {back.Query().Get("code")},
		"state": {back.Query().Get("state")},
	}
	cb := httptest.NewRequest(http.MethodPost, "/auth/oidc/"+slug+"/callback", strings.NewReader(form.Encode()))
	cb.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cb.Host = "velm.test"
	cb.AddCookie(session)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, cb)

	if rec.Code != http.StatusFound {
		t.Fatalf("callback returned %d, want 302 (body: %s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); strings.Contains(loc, "error=") {
		t.Fatalf("callback redirected with an error: %s", loc)
	}
	if !sessionIsAuthenticated(t, oidcRun{final: rec, session: session}) {
		t.Fatal("form_post callback did not issue an authenticated session")
	}

	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM _user_identity WHERE provider_slug = $1`, slug).Scan(&n); err != nil {
		t.Fatalf("count identity: %v", err)
	}
	if n != 1 {
		t.Fatalf("wrote %d identity rows, want 1", n)
	}
}
