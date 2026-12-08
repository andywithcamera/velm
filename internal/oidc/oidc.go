// Package oidc is a deliberately small OpenID Connect client: enough to start an
// authorisation-code flow with PKCE, exchange the code, and verify the id_token
// against the provider's published keys. It is not a general purpose OIDC
// library. Velm needs exactly one flow, so the code here is small enough to
// audit in one sitting, which is the point.
//
// What is deliberately NOT here: dynamic registration, implicit or hybrid
// flows, refresh tokens (Velm sessions are its own cookies, not provider
// tokens), userinfo calls (the id_token carries everything Velm uses, and
// calling userinfo would be a second trust decision for no extra certainty),
// and token introspection.
package oidc

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrProviderNotFound is returned when discovery cannot reach or parse the
// issuer's metadata. Callers surface it as "this provider is misconfigured",
// never as a login failure, because the two need different fixes.
var ErrProviderNotFound = errors.New("oidc provider metadata unavailable")

// Provider is the subset of the discovery document Velm uses.
type Provider struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

// Config is one configured application at one provider.
type Config struct {
	ClientID     string
	ClientSecret string
	// ClientSecretFunc, when set, supplies the client secret for one exchange
	// instead of ClientSecret. Apple needs this: its secret is a JWT signed
	// with a private key and valid for minutes, so it must be minted at the
	// moment of use rather than stored and reused.
	ClientSecretFunc func() (string, error)
	RedirectURL      string
	Scopes           []string
	// ResponseMode, when set, is sent on the authorisation request. Apple
	// requires "form_post": it returns the code as a cross-site POST rather
	// than in the query string, so the callback must read the body.
	ResponseMode string
}

// secret resolves the client secret for one exchange.
func (cfg Config) secret() (string, error) {
	if cfg.ClientSecretFunc != nil {
		return cfg.ClientSecretFunc()
	}
	return cfg.ClientSecret, nil
}

// Claims is what Velm reads out of a verified id_token. Anything not listed is
// ignored rather than passed around.
type Claims struct {
	Issuer        string
	Subject       string
	Audience      []string
	Email         string
	EmailVerified bool
	Name          string
	Nonce         string
	Expiry        time.Time
}

// Client caches discovery documents and JWKS so a login does not cost two extra
// round trips to the provider, and so a provider outage does not immediately
// break logins that were already configured.
type Client struct {
	HTTP *http.Client

	mu      sync.Mutex
	meta    map[string]*cachedMeta
	jwks    map[string]*cachedJWKS
	nowFunc func() time.Time
}

type cachedMeta struct {
	provider *Provider
	expires  time.Time
}

type cachedJWKS struct {
	keys    map[string]any // kid -> public key
	expires time.Time
}

// MetadataTTL and JWKSTTL bound how long a bad or rotated upstream document can
// keep hurting us. Neither is a security boundary — the keys are re-fetched when
// an unknown kid arrives — they bound staleness, not trust.
const (
	MetadataTTL = 1 * time.Hour
	JWKSTTL     = 1 * time.Hour
)

func NewClient() *Client {
	return &Client{
		HTTP:    &http.Client{Timeout: 10 * time.Second},
		meta:    map[string]*cachedMeta{},
		jwks:    map[string]*cachedJWKS{},
		nowFunc: time.Now,
	}
}

func (c *Client) now() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

// DiscoveryURL turns a configured issuer into its discovery document URL. The
// issuer may be given with or without the well-known suffix, because operators
// paste both forms, and neither is wrong.
func DiscoveryURL(issuer string) string {
	issuer = strings.TrimRight(strings.TrimSpace(issuer), "/")
	if strings.HasSuffix(issuer, "/.well-known/openid-configuration") {
		return issuer
	}
	// Microsoft records its issuer as .../v2.0 but serves discovery at
	// .../v2.0/.well-known/openid-configuration, which this produces.
	return issuer + "/.well-known/openid-configuration"
}

// Discover fetches and caches the provider metadata for an issuer.
func (c *Client) Discover(ctx context.Context, issuer string) (*Provider, error) {
	issuer = strings.TrimSpace(issuer)
	if issuer == "" {
		return nil, fmt.Errorf("%w: empty issuer", ErrProviderNotFound)
	}
	c.mu.Lock()
	if m, ok := c.meta[issuer]; ok && c.now().Before(m.expires) {
		c.mu.Unlock()
		return m.provider, nil
	}
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DiscoveryURL(issuer), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderNotFound, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderNotFound, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: discovery returned %d", ErrProviderNotFound, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderNotFound, err)
	}
	var p Provider
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderNotFound, err)
	}
	if p.AuthorizationEndpoint == "" || p.TokenEndpoint == "" || p.JWKSURI == "" {
		return nil, fmt.Errorf("%w: document is missing required endpoints", ErrProviderNotFound)
	}
	// The document must not claim a different issuer than the one asked for:
	// otherwise a redirect at the configured issuer could point the flow at
	// somebody else's endpoints while still passing issuer checks later.
	if p.Issuer != "" && !issuerMatches(p.Issuer, strings.TrimRight(issuer, "/")) {
		return nil, fmt.Errorf("%w: document issuer %q does not match %q", ErrProviderNotFound, p.Issuer, issuer)
	}

	c.mu.Lock()
	c.meta[issuer] = &cachedMeta{provider: &p, expires: c.now().Add(MetadataTTL)}
	c.mu.Unlock()
	return &p, nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// StateNonceVerifier returns fresh random values for the three secrets one
// authorisation attempt needs: the state (CSRF on the callback), the nonce
// (replay binding inside the id_token), and the PKCE verifier.
func StateNonceVerifier() (state, nonce, verifier string, err error) {
	state, err = randomURLSafe(32)
	if err != nil {
		return "", "", "", err
	}
	nonce, err = randomURLSafe(32)
	if err != nil {
		return "", "", "", err
	}
	verifier, err = randomURLSafe(48)
	if err != nil {
		return "", "", "", err
	}
	return state, nonce, verifier, nil
}

func randomURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := readRandom(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// CodeChallenge is the S256 PKCE challenge for a verifier.
func CodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// AuthCodeURL builds the URL the browser is sent to.
func (c *Client) AuthCodeURL(p *Provider, cfg Config, state, nonce, verifier, loginHint string) (string, error) {
	if cfg.ClientID == "" {
		return "", errors.New("oidc: client id is not configured")
	}
	if p == nil || p.AuthorizationEndpoint == "" {
		return "", errors.New("oidc: provider metadata is missing the authorisation endpoint")
	}
	u, err := url.Parse(p.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("oidc: bad authorisation endpoint: %w", err)
	}
	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	if !contains(scopes, "openid") {
		scopes = append([]string{"openid"}, scopes...)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURL)
	q.Set("scope", strings.Join(scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", CodeChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	if cfg.ResponseMode != "" {
		q.Set("response_mode", cfg.ResponseMode)
	}
	if strings.TrimSpace(loginHint) != "" {
		q.Set("login_hint", strings.TrimSpace(loginHint))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
