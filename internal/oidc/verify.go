package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// TokenExchangeError is a failure at the token endpoint. It carries the
// provider's error code and description because they are the only diagnosable
// facts in a failed exchange, and an operator staring at "login failed" needs
// them in the log.
type TokenExchangeError struct {
	StatusCode  int
	Code        string
	Description string
}

func (e *TokenExchangeError) Error() string {
	if e.Code == "" && e.Description == "" {
		return fmt.Sprintf("oidc: token endpoint returned %d", e.StatusCode)
	}
	return fmt.Sprintf("oidc: token endpoint returned %d: %s %s", e.StatusCode, e.Code, e.Description)
}

// Exchange redeems an authorisation code for an id_token.
//
// Client credentials go in the POST body (client_secret_post). All three
// providers Velm supports accept that; Apple requires it. Sending both basic auth
// and body credentials is rejected by some servers as ambiguous, so the code
// picks one method and sticks to it.
func (c *Client) Exchange(ctx context.Context, p *Provider, cfg Config, code, verifier string) (string, error) {
	if p == nil || p.TokenEndpoint == "" {
		return "", errors.New("oidc: provider metadata is missing the token endpoint")
	}
	if code == "" {
		return "", errors.New("oidc: authorisation code is missing")
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", cfg.RedirectURL)
	form.Set("client_id", cfg.ClientID)
	// Resolved per exchange, not read from the struct: Apple's secret is a
	// short-lived signed JWT and must not outlive this call.
	secret, err := cfg.secret()
	if err != nil {
		return "", fmt.Errorf("oidc: client secret: %w", err)
	}
	if secret != "" {
		form.Set("client_secret", secret)
	}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("oidc: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("oidc: token request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("oidc: read token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		te := &TokenExchangeError{StatusCode: resp.StatusCode}
		var parsed struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		if json.Unmarshal(body, &parsed) == nil {
			te.Code = parsed.Error
			te.Description = parsed.Description
		}
		return "", te
	}

	var tok struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		// Some providers answer form-encoded. Accept it rather than fail with a
		// JSON error that hides the real cause.
		if vals, ferr := url.ParseQuery(string(body)); ferr == nil && vals.Get("id_token") != "" {
			tok.IDToken = vals.Get("id_token")
		} else {
			return "", fmt.Errorf("oidc: unparseable token response: %w", err)
		}
	}
	if tok.IDToken == "" {
		return "", errors.New("oidc: token response carried no id_token")
	}
	return tok.IDToken, nil
}

// ErrInvalidToken covers every way a presented id_token fails verification.
// The detail is logged; the caller only ever shows a generic message, because
// telling a visitor which check failed helps an attacker more than a user.
var ErrInvalidToken = errors.New("oidc: id_token failed verification")

// VerifyIDToken checks the signature against the provider's JWKS and then the
// claims Velm relies on: issuer, audience, expiry and nonce.
//
// Only RS256 is accepted. Every provider Velm supports signs with it, and
// pinning the algorithm closes the "alg: none" and key-confusion families at the
// door rather than relying on the library's defaults.
func (c *Client) VerifyIDToken(ctx context.Context, p *Provider, cfg Config, rawToken, expectedNonce string) (*Claims, error) {
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithLeeway(60*time.Second),
	)

	parsed, err := parser.ParseWithClaims(rawToken, jwt.MapClaims{}, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return c.keyFor(ctx, p, kid)
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if !parsed.Valid {
		return nil, fmt.Errorf("%w: token is not valid", ErrInvalidToken)
	}

	mc, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected claim shape", ErrInvalidToken)
	}

	claims := &Claims{
		Issuer:        stringClaim(mc, "iss"),
		Subject:       stringClaim(mc, "sub"),
		Email:         stringClaim(mc, "email"),
		EmailVerified: boolClaim(mc, "email_verified"),
		Name:          firstNonEmpty(stringClaim(mc, "name"), stringClaim(mc, "preferred_username")),
		Nonce:         stringClaim(mc, "nonce"),
	}
	claims.Audience = audienceClaim(mc)

	if err := checkIssuer(claims.Issuer, p.Issuer); err != nil {
		return nil, err
	}
	if err := checkAudience(claims, mc, cfg.ClientID); err != nil {
		return nil, err
	}
	if claims.Subject == "" {
		return nil, fmt.Errorf("%w: no subject", ErrInvalidToken)
	}
	if exp, err := mc.GetExpirationTime(); err == nil && exp != nil {
		claims.Expiry = exp.Time
	} else {
		// No usable exp: refuse. An id_token without an expiry never dies.
		return nil, fmt.Errorf("%w: no expiry", ErrInvalidToken)
	}
	if expectedNonce != "" && claims.Nonce != expectedNonce {
		return nil, fmt.Errorf("%w: nonce mismatch", ErrInvalidToken)
	}
	return claims, nil
}

func checkIssuer(got, expected string) error {
	if issuerMatches(expected, got) {
		return nil
	}
	return fmt.Errorf("%w: issuer %q is not %q", ErrInvalidToken, got, expected)
}

// tenantTemplate is the placeholder Microsoft's multi-tenant discovery uses in
// place of the caller's tenant id.
const tenantTemplate = "{tenantid}"

var tenantSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// issuerMatches compares an expected issuer with an actual one, allowing exactly
// one documented exception: a template issuer containing {tenantid}, where any
// single path segment is acceptable.
//
// This exists because Entra's discovery document at .../common/v2.0 reports the
// issuer as https://login.microsoftonline.com/{tenantid}/v2.0, and the real
// id_token carries the caller's tenant id there. An exact match would reject
// every multi-tenant Microsoft login. The wildcard is one path segment matched
// against a conservative character class, so it cannot swallow a slash, a query
// or a different host.
func issuerMatches(expected, actual string) bool {
	expected = strings.TrimRight(strings.TrimSpace(expected), "/")
	actual = strings.TrimRight(strings.TrimSpace(actual), "/")
	if expected == actual {
		return true
	}
	if !strings.Contains(expected, tenantTemplate) {
		return false
	}
	partsE := strings.Split(expected, "/")
	partsA := strings.Split(actual, "/")
	if len(partsE) != len(partsA) {
		return false
	}
	for i := range partsE {
		if partsE[i] == tenantTemplate {
			if !tenantSegment.MatchString(partsA[i]) {
				return false
			}
			continue
		}
		if partsE[i] != partsA[i] {
			return false
		}
	}
	return true
}

func checkAudience(claims *Claims, mc jwt.MapClaims, clientID string) error {
	if clientID == "" {
		return fmt.Errorf("%w: no client id configured", ErrInvalidToken)
	}
	found := false
	for _, a := range claims.Audience {
		if a == clientID {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("%w: audience does not include this client", ErrInvalidToken)
	}
	// When a token is issued for several audiences, the spec requires azp to
	// name the party it was actually issued to. Without this check a token
	// minted for a sibling application in the same tenant would be accepted.
	if len(claims.Audience) > 1 {
		azp := stringClaim(mc, "azp")
		if azp == "" || azp != clientID {
			return fmt.Errorf("%w: azp %q is not this client", ErrInvalidToken, azp)
		}
	}
	return nil
}

func stringClaim(mc jwt.MapClaims, key string) string {
	v, ok := mc[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func boolClaim(mc jwt.MapClaims, key string) bool {
	switch v := mc[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func audienceClaim(mc jwt.MapClaims) []string {
	switch v := mc["aud"].(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// keyFor returns the RSA key for a kid from the provider's JWKS, refreshing a
// stale cache once if the kid is unknown. A rotation upstream therefore costs a
// fetch, not an outage.
func (c *Client) keyFor(ctx context.Context, p *Provider, kid string) (any, error) {
	keys, err := c.jwksFor(ctx, p, false)
	if err == nil {
		if k, ok := keys[kid]; ok {
			return k, nil
		}
	}
	keys, err = c.jwksFor(ctx, p, true)
	if err != nil {
		return nil, err
	}
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	// A single-key JWKS with no kid is legal; use it rather than fail, but only
	// when exactly one key exists so there is no ambiguity about which.
	if kid == "" && len(keys) == 1 {
		for _, k := range keys {
			return k, nil
		}
	}
	if len(keys) == 1 && kid == "" {
		for _, k := range keys {
			return k, nil
		}
	}
	return nil, fmt.Errorf("oidc: no key for kid %q", kid)
}

func (c *Client) jwksFor(ctx context.Context, p *Provider, force bool) (map[string]any, error) {
	if p == nil || p.JWKSURI == "" {
		return nil, errors.New("oidc: provider metadata is missing jwks_uri")
	}
	c.mu.Lock()
	if !force {
		if entry, ok := c.jwks[p.JWKSURI]; ok && c.now().Before(entry.expires) {
			c.mu.Unlock()
			return entry.keys, nil
		}
	}
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.JWKSURI, nil)
	if err != nil {
		return nil, fmt.Errorf("oidc: build jwks request: %w", err)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: jwks fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: jwks returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("oidc: read jwks: %w", err)
	}

	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("oidc: parse jwks: %w", err)
	}
	keys := map[string]any{}
	for _, k := range doc.Keys {
		// Only signature keys that are actual RSA keys. A JWKS may also carry
		// encryption keys, and honouring one as a signature key would be a
		// downgrade.
		if k.Kty != "RSA" {
			continue
		}
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if k.Alg != "" && k.Alg != "RS256" {
			continue
		}
		pub, err := rsaPublicKey(k.N, k.E)
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return nil, errors.New("oidc: jwks contained no usable RSA signing keys")
	}
	c.mu.Lock()
	c.jwks[p.JWKSURI] = &cachedJWKS{keys: keys, expires: c.now().Add(JWKSTTL)}
	c.mu.Unlock()
	return keys, nil
}
