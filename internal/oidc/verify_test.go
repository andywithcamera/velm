package oidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestIssuerMatchesExactAndTenantTemplate(t *testing.T) {
	cases := []struct {
		expected, actual string
		want             bool
		why              string
	}{
		{"https://accounts.google.com", "https://accounts.google.com", true, "exact"},
		{"https://accounts.google.com/", "https://accounts.google.com", true, "trailing slash"},
		{"https://accounts.google.com", "https://accounts.google.com/evil", false, "extra segment"},
		{"https://accounts.google.com", "https://evil.com", false, "different host"},
		{"https://accounts.google.com", "https://accounts.google.com.evil.com", false, "suffix trick"},
		{
			"https://login.microsoftonline.com/{tenantid}/v2.0",
			"https://login.microsoftonline.com/6f1a2b3c-1111-2222-3333-444455556666/v2.0",
			true, "tenant template with a guid",
		},
		{
			"https://login.microsoftonline.com/{tenantid}/v2.0",
			"https://login.microsoftonline.com/contoso.onmicrosoft.com/v2.0",
			true, "tenant template with a verified domain",
		},
		{
			"https://login.microsoftonline.com/{tenantid}/v2.0",
			"https://login.microsoftonline.com/a/b/v2.0",
			false, "tenant template must not span a slash",
		},
		{
			"https://login.microsoftonline.com/{tenantid}/v2.0",
			"https://evil.com/6f1a2b3c-1111-2222-3333-444455556666/v2.0",
			false, "tenant template must not change the host",
		},
	}
	for _, c := range cases {
		if got := issuerMatches(c.expected, c.actual); got != c.want {
			t.Errorf("issuerMatches(%q, %q) = %v, want %v (%s)",
				c.expected, c.actual, got, c.want, c.why)
		}
	}
}

func TestCodeChallengeIsS256OfTheVerifier(t *testing.T) {
	// RFC 7636 appendix B: the published verifier and its challenge.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := CodeChallenge(verifier); got != want {
		t.Fatalf("CodeChallenge = %q, want %q", got, want)
	}
}

func TestDiscoveryURL(t *testing.T) {
	cases := map[string]string{
		"https://accounts.google.com":                         "https://accounts.google.com/.well-known/openid-configuration",
		"https://accounts.google.com/":                        "https://accounts.google.com/.well-known/openid-configuration",
		"https://login.microsoftonline.com/common/v2.0":       "https://login.microsoftonline.com/common/v2.0/.well-known/openid-configuration",
		"https://x.example/.well-known/openid-configuration":  "https://x.example/.well-known/openid-configuration",
		"https://x.example/.well-known/openid-configuration/": "https://x.example/.well-known/openid-configuration",
	}
	for in, want := range cases {
		if got := DiscoveryURL(in); got != want {
			t.Errorf("DiscoveryURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStateNonceVerifierAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		state, nonce, verifier, err := StateNonceVerifier()
		if err != nil {
			t.Fatalf("StateNonceVerifier: %v", err)
		}
		for _, v := range []string{state, nonce, verifier} {
			if v == "" {
				t.Fatal("empty value produced")
			}
			if seen[v] {
				t.Fatal("duplicate value produced")
			}
			seen[v] = true
		}
		// A PKCE verifier is 43-128 characters of unreserved characters.
		if len(verifier) < 43 {
			t.Fatalf("verifier is %d characters, shorter than the RFC minimum", len(verifier))
		}
	}
}

// signedToken builds an RS256 id_token for the verification tests below.
func signedToken(t *testing.T, key *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return s
}

// testKey generates a signing key and a provider whose JWKS serves its public
// half. The client fetches keys over HTTP exactly as it does in production, so
// these tests cover the JWKS path and not a shortcut around it.
func testKey(t *testing.T) (*rsa.PrivateKey, *Provider) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	n := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"keys":[{"kty":"RSA","kid":"k1","use":"sig","alg":"RS256","n":"` + n + `","e":"` + e + `"}]}`))
	}))
	t.Cleanup(srv.Close)

	p := &Provider{Issuer: "https://idp.example", JWKSURI: srv.URL + "/jwks"}
	return key, p
}

// verifyWithKeys runs the real verification path with a fresh client, so no
// cached JWKS from an earlier test can make a rejection pass for the wrong
// reason.
func verifyWithKeys(t *testing.T, p *Provider, raw, nonce string) (*Claims, error) {
	t.Helper()
	c := NewClient()
	return c.VerifyIDToken(context.Background(), p, Config{ClientID: "client-abc"}, raw, nonce)
}

func baseClaims(now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss":            "https://idp.example",
		"sub":            "user-123",
		"aud":            "client-abc",
		"exp":            now.Add(5 * time.Minute).Unix(),
		"iat":            now.Unix(),
		"nonce":          "the-nonce",
		"email":          "person@example.com",
		"email_verified": true,
		"name":           "Person Example",
	}
}

func TestVerifyIDTokenAcceptsAGoodToken(t *testing.T) {
	key, p := testKey(t)
	now := time.Now()
	raw := signedToken(t, key, "k1", baseClaims(now))

	claims, err := verifyWithKeys(t, p, raw, "the-nonce")
	if err != nil {
		t.Fatalf("expected the token to verify: %v", err)
	}
	if claims.Subject != "user-123" || claims.Email != "person@example.com" || !claims.EmailVerified {
		t.Fatalf("claims read back wrong: %+v", claims)
	}
}

func TestVerifyIDTokenRejections(t *testing.T) {
	key, p := testKey(t)
	now := time.Now()

	cases := []struct {
		name   string
		mutate func(jwt.MapClaims)
		nonce  string
		why    string
	}{
		{"wrong issuer", func(c jwt.MapClaims) { c["iss"] = "https://evil.example" }, "the-nonce", "issuer must match"},
		{"wrong audience", func(c jwt.MapClaims) { c["aud"] = "someone-else" }, "the-nonce", "audience must be this client"},
		{"nonce mismatch", func(c jwt.MapClaims) {}, "different-nonce", "nonce binds the token to this flow"},
		{"expired", func(c jwt.MapClaims) { c["exp"] = now.Add(-10 * time.Minute).Unix() }, "the-nonce", "expired tokens are refused"},
		{"no subject", func(c jwt.MapClaims) { delete(c, "sub") }, "the-nonce", "a token without a subject identifies nobody"},
		{
			"multiple audiences without azp",
			func(c jwt.MapClaims) { c["aud"] = []string{"client-abc", "sibling-app"} },
			"the-nonce", "azp is required when aud has several entries",
		},
		{
			"multiple audiences with the wrong azp",
			func(c jwt.MapClaims) { c["aud"] = []string{"client-abc", "sibling-app"}; c["azp"] = "sibling-app" },
			"the-nonce", "azp must name this client",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claims := baseClaims(now)
			c.mutate(claims)
			raw := signedToken(t, key, "k1", claims)
			if _, err := verifyWithKeys(t, p, raw, c.nonce); err == nil {
				t.Fatalf("expected rejection: %s", c.why)
			}
		})
	}
}

func TestVerifyIDTokenRejectsUnsignedAndWrongKey(t *testing.T) {
	key, p := testKey(t)
	now := time.Now()

	// alg=none must never be honoured.
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, baseClaims(now)).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("build unsigned token: %v", err)
	}
	if _, err := verifyWithKeys(t, p, unsigned, "the-nonce"); err == nil {
		t.Fatal("an alg=none token was accepted")
	}

	// A token signed by a different key is the classic forgery.
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	if _, err := verifyWithKeys(t, p, signedToken(t, otherKey, "k1", baseClaims(now)), "the-nonce"); err == nil {
		t.Fatal("a token signed by an unrelated key was accepted")
	}

	// An unknown kid with a single published key is still refused unless the
	// published key actually verifies it — here it must fail signature check.
	if _, err := verifyWithKeys(t, p, signedToken(t, key, "unknown-kid", baseClaims(now)), "the-nonce"); err == nil {
		t.Fatal("an unknown kid should not verify")
	}
}

func TestAuthCodeURLIncludesPKCEAndNonce(t *testing.T) {
	p := &Provider{
		Issuer:                "https://idp.example",
		AuthorizationEndpoint: "https://idp.example/auth",
	}
	cfg := Config{ClientID: "client-abc", RedirectURL: "https://velm.example/cb", Scopes: []string{"email"}}
	u, err := NewClient().AuthCodeURL(p, cfg, "st", "no", "ver", "")
	if err != nil {
		t.Fatalf("AuthCodeURL: %v", err)
	}
	for _, want := range []string{
		"response_type=code",
		"client_id=client-abc",
		"state=st",
		"nonce=no",
		"code_challenge_method=S256",
		"scope=openid+email",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("authorisation URL is missing %q: %s", want, u)
		}
	}
}
