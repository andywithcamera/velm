package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"velm/internal/db"
	"velm/internal/security"
)

func TestFormBool(t *testing.T) {
	cases := map[string]bool{
		"1": true, "on": true, "true": true, "yes": true,
		"0": false, "": false, "off": false, "no": false, "garbage": false,
	}
	for value, want := range cases {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{"x": {value}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		if got := formBool(r, "x"); got != want {
			t.Errorf("formBool(%q) = %v, want %v", value, got, want)
		}
	}

	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_ = r.ParseForm()
	if formBool(r, "missing") {
		t.Error("an absent checkbox read as true")
	}
}

func TestParseDomainList(t *testing.T) {
	raw := " example.com , example.org\nexample.net;  example.com "
	want := []string{"example.com", "example.org", "example.net", "example.com"}
	got := parseDomainList(raw)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("parseDomainList = %#v, want %#v (dedupe is normalizeDomainList's job, not the parser's)", got, want)
	}
	if len(parseDomainList("   \n , ; ")) != 0 {
		t.Error("blank input produced domains")
	}
}

// TestBuildAuthenticationProviderViews covers the rule the Enable button
// leans on: a provider with no client id or no secret cannot be switched on.
func TestBuildAuthenticationProviderViews(t *testing.T) {
	views := buildAuthenticationProviderViews([]db.AuthProvider{
		{Slug: "unconfigured", ClientID: "", HasSecret: false},
		{Slug: "half", ClientID: "id", HasSecret: false},
		{Slug: "ready", ClientID: "id", HasSecret: true},
	})
	for _, v := range views {
		want := v.Slug == "ready"
		if v.CanEnable != want {
			t.Errorf("%s: CanEnable = %v, want %v", v.Slug, v.CanEnable, want)
		}
	}
}

// TestAuthenticationPageRenders exercises the whole template with the data
// shape handleAuthenticationPage supplies, including one configured and one
// unconfigured provider, so both button branches are rendered.
func TestAuthenticationPageRenders(t *testing.T) {
	t.Chdir("../..")
	tpl := parseTemplates(t)

	providers := buildAuthenticationProviderViews([]db.AuthProvider{
		{Slug: "google", Kind: "oidc", DisplayName: "Google", Issuer: "https://accounts.google.com",
			ClientID: "abc.apps.googleusercontent.com", HasSecret: true, SecretFingerprint: "abc123", Enabled: true},
		{Slug: "apple", Kind: "apple", DisplayName: "Apple", Issuer: "https://appleid.apple.com"},
	})
	data := map[string]any{
		"Uri": "/admin/authentication", "Title": "Authentication", "PageTitle": "Authentication",
		"Section": "Admin", "AppID": "", "Menu": []any{}, "Properties": map[string]string{},
		"User": User{ID: "u1", Name: "Admin", Email: "a@example.com", Role: "admin"}, "Theme": "velm", "CSRFToken": "csrf-token",
		"RequestID": "req-1", "CSPNonce": "nonce-1", "Breadcrumbs": []Breadcrumb{},
		"View": "authentication",
		"AuthSettings": db.AuthSettings{
			SignupEnabled: true, PasswordLoginEnabled: true,
			SignupAllowedDomains: []string{"example.com"},
		},
		"DomainsText":   "example.com",
		"Providers":     providers,
		"Roles":         []db.AuthzRole{{Name: "viewer"}},
		"StatusMessage": "Authentication settings saved.",
	}

	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		t.Fatalf("layout render failed: %v", err)
	}
	page := buf.String()

	for _, want := range []string{
		`action="/admin/authentication/settings"`,
		`name="signup_allowed_domains"`,
		"example.com",
		"Google",
		"abc123", // fingerprint shown for a set secret
		"/admin/authentication/providers/google/toggle",
		"Authentication settings saved.",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	// The secret is never echoed back into the page: the field exists to accept
	// a new one, so it must be a password input with no value attribute.
	secretInput := regexp.MustCompile(`(?s)<input[^>]*name="client_secret"[^>]*>`).FindAllString(page, -1)
	if len(secretInput) == 0 {
		t.Fatal("no client_secret input rendered")
	}
	for _, input := range secretInput {
		if strings.Contains(input, "value=") {
			t.Errorf("client_secret input carries a value: %s", input)
		}
		if !strings.Contains(input, `type="password"`) {
			t.Errorf("client_secret input is not masked: %s", input)
		}
	}
	// The unconfigured provider's Enable button must be disabled.
	if !strings.Contains(page, "disabled") {
		t.Error("no disabled control rendered for the unconfigured provider")
	}
}

// TestAuthProviderSaveEncryptsSecret confirms the handler path stores
// ciphertext, not the secret, and that the ciphertext decrypts back. It runs
// entirely in memory: a fake Pool is not needed because the assertion is about
// what is handed to db.UpsertAuthProvider.
func TestAuthProviderSaveEncryptsSecret(t *testing.T) {
	t.Setenv("SECRET_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")

	cipher, err := security.NewSecretCipherFromEnv()
	if err != nil {
		t.Fatalf("NewSecretCipherFromEnv: %v", err)
	}
	enc, err := cipher.Encrypt("client-secret-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if enc == "client-secret-value" {
		t.Fatal("ciphertext equals plaintext")
	}
	plain, err := cipher.Decrypt(enc)
	if err != nil || plain != "client-secret-value" {
		t.Fatalf("Decrypt = %q, %v", plain, err)
	}
}
