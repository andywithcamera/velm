package db

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

// Auth provider kinds. Kept as constants so the Go side and the CHECK
// constraint in 108_auth_settings.sql cannot drift apart unnoticed.
const (
	AuthProviderKindOIDC  = "oidc"
	AuthProviderKindApple = "apple"
)

// AuthProvider is one external identity provider. The encrypted secret never
// leaves the database: callers that need to authenticate use
// DecryptedClientSecret, and the admin page reads SecretFingerprint instead.
type AuthProvider struct {
	Slug              string
	Kind              string
	DisplayName       string
	Issuer            string
	ClientID          string
	Scopes            string
	Enabled           bool
	SortOrder         int
	HasSecret         bool
	SecretFingerprint string
}

const authProviderColumns = `slug, kind, display_name, issuer, client_id, scopes, enabled, sort_order, client_secret_enc`

// ListAuthProviders returns every configured provider, enabled or not. This is
// the admin view; the login page uses ListEnabledAuthProviders so a disabled
// provider cannot be offered, and cannot be probed for existence through the
// start route.
func ListAuthProviders(ctx context.Context) ([]AuthProvider, error) {
	if Pool == nil {
		return nil, fmt.Errorf("database pool is not initialized")
	}
	rows, err := Pool.Query(ctx, `SELECT `+authProviderColumns+` FROM _auth_provider ORDER BY sort_order, slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAuthProviders(rows)
}

// ListEnabledAuthProviders returns only the providers a user may actually sign
// in with, in display order.
func ListEnabledAuthProviders(ctx context.Context) ([]AuthProvider, error) {
	if Pool == nil {
		return nil, fmt.Errorf("database pool is not initialized")
	}
	rows, err := Pool.Query(ctx, `SELECT `+authProviderColumns+` FROM _auth_provider WHERE enabled ORDER BY sort_order, slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAuthProviders(rows)
}

func scanAuthProviders(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}) ([]AuthProvider, error) {
	var out []AuthProvider
	for rows.Next() {
		var p AuthProvider
		var secretEnc string
		if err := rows.Scan(&p.Slug, &p.Kind, &p.DisplayName, &p.Issuer, &p.ClientID,
			&p.Scopes, &p.Enabled, &p.SortOrder, &secretEnc); err != nil {
			return nil, err
		}
		p.HasSecret = secretEnc != ""
		p.SecretFingerprint = secretFingerprint(secretEnc)
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetAuthProvider returns one provider by slug, whether or not it is enabled.
// Start and callback handlers are responsible for refusing a disabled one.
func GetAuthProvider(ctx context.Context, slug string) (*AuthProvider, error) {
	if Pool == nil {
		return nil, fmt.Errorf("database pool is not initialized")
	}
	row := Pool.QueryRow(ctx, `SELECT `+authProviderColumns+` FROM _auth_provider WHERE slug = $1`, slug)
	var p AuthProvider
	var secretEnc string
	if err := row.Scan(&p.Slug, &p.Kind, &p.DisplayName, &p.Issuer, &p.ClientID,
		&p.Scopes, &p.Enabled, &p.SortOrder, &secretEnc); err != nil {
		return nil, err
	}
	p.HasSecret = secretEnc != ""
	p.SecretFingerprint = secretFingerprint(secretEnc)
	return &p, nil
}

// CountEnabledAuthProviders is used by the password-login lockout guard.
func CountEnabledAuthProviders(ctx context.Context) (int, error) {
	if Pool == nil {
		return 0, fmt.Errorf("database pool is not initialized")
	}
	var n int
	err := Pool.QueryRow(ctx, `SELECT COUNT(*) FROM _auth_provider WHERE enabled`).Scan(&n)
	return n, err
}

// UpsertAuthProvider writes the non-secret fields of a provider. When
// encryptedSecret is empty the stored secret is left untouched, so an admin
// can edit an issuer without re-typing the secret — and without the browser
// ever having held it.
func UpsertAuthProvider(ctx context.Context, p AuthProvider, encryptedSecret string) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	if err := ValidateAuthProvider(p); err != nil {
		return err
	}
	if encryptedSecret == "" {
		_, err := Pool.Exec(ctx, `
			UPDATE _auth_provider
			SET kind = $2, display_name = $3, issuer = $4, client_id = $5,
			    scopes = $6, sort_order = $7, _updated_at = NOW()
			WHERE slug = $1
		`, p.Slug, p.Kind, p.DisplayName, p.Issuer, p.ClientID, p.Scopes, p.SortOrder)
		return err
	}
	_, err := Pool.Exec(ctx, `
		INSERT INTO _auth_provider (slug, kind, display_name, issuer, client_id, scopes, sort_order, client_secret_enc, _updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
		ON CONFLICT (slug) DO UPDATE SET
			kind = EXCLUDED.kind,
			display_name = EXCLUDED.display_name,
			issuer = EXCLUDED.issuer,
			client_id = EXCLUDED.client_id,
			scopes = EXCLUDED.scopes,
			sort_order = EXCLUDED.sort_order,
			client_secret_enc = EXCLUDED.client_secret_enc,
			_updated_at = NOW()
	`, p.Slug, p.Kind, p.DisplayName, p.Issuer, p.ClientID, p.Scopes, p.SortOrder, encryptedSecret)
	return err
}

// SetAuthProviderEnabled flips one provider. Enabling refuses a provider that
// has no client id or no secret: an enabled half-configured provider is a
// button on the login page that fails after the redirect, which reads to the
// user as "this instance is broken".
func SetAuthProviderEnabled(ctx context.Context, slug string, enabled bool) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	if enabled {
		p, err := GetAuthProvider(ctx, slug)
		if err != nil {
			return err
		}
		if strings.TrimSpace(p.ClientID) == "" {
			return fmt.Errorf("%s cannot be enabled without a client id", p.DisplayName)
		}
		if !p.HasSecret {
			return fmt.Errorf("%s cannot be enabled without a client secret", p.DisplayName)
		}
	}
	_, err := Pool.Exec(ctx, `UPDATE _auth_provider SET enabled = $2, _updated_at = NOW() WHERE slug = $1`, slug, enabled)
	return err
}

// DeleteAuthProvider removes a provider row. Provider identities already bound
// to users live in _user_identity (issue #389) and are not deleted here: the
// accounts remain, they just lose that way in.
func DeleteAuthProvider(ctx context.Context, slug string) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	_, err := Pool.Exec(ctx, `DELETE FROM _auth_provider WHERE slug = $1`, slug)
	return err
}

// GetAuthProviderSecret returns the stored ciphertext for a provider. The
// caller decrypts with its own cipher; this package never holds a key, so a
// bug here cannot print a plaintext secret into a log line.
func GetAuthProviderSecret(ctx context.Context, slug string) (string, error) {
	if Pool == nil {
		return "", fmt.Errorf("database pool is not initialized")
	}
	var enc string
	err := Pool.QueryRow(ctx, `SELECT client_secret_enc FROM _auth_provider WHERE slug = $1`, slug).Scan(&enc)
	return enc, err
}

var authProviderSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ValidateAuthProvider applies the rules the table cannot express.
func ValidateAuthProvider(p AuthProvider) error {
	if !authProviderSlugPattern.MatchString(p.Slug) {
		return fmt.Errorf("slug %q must be lowercase letters, digits and hyphens", p.Slug)
	}
	if p.Kind != AuthProviderKindOIDC && p.Kind != AuthProviderKindApple {
		return fmt.Errorf("unknown provider kind %q", p.Kind)
	}
	if strings.TrimSpace(p.DisplayName) == "" {
		return fmt.Errorf("a display name is required")
	}
	if p.Issuer != "" && !strings.HasPrefix(p.Issuer, "https://") {
		return fmt.Errorf("issuer must be an https URL")
	}
	if p.Kind == AuthProviderKindOIDC && p.Issuer == "" {
		return fmt.Errorf("an OIDC provider needs an issuer URL")
	}
	return nil
}

// secretFingerprint is a stable, non-reversible hint that a secret is set and
// which one. It is computed over the ciphertext, so it changes when the secret
// changes and reveals nothing about the plaintext.
func secretFingerprint(ciphertext string) string {
	if ciphertext == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(ciphertext))
	return base64.RawURLEncoding.EncodeToString(sum[:6])
}
