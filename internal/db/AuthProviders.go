package db

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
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
	// Apple identifiers. Both are public — they travel in the signed client
	// secret's header and claims, not as a bearer — so they live in
	// _property beside the client id, not in the encrypted column. The .p8
	// private key is the secret and goes in client_secret_enc.
	AppleTeamID string
	AppleKeyID  string
}

// authProviderColumns reads the catalog columns plus the client id, which lives
// in _property (auth.provider.<slug>.client_id) rather than in _auth_provider.
//
// The property is fetched as a scalar subquery with LIMIT 1, not as a LEFT JOIN:
// _property has no unique constraint on key — handleRootRoute.go meets the same
// constraint — so a duplicated row would otherwise multiply the provider list.
const authProviderColumns = `p.slug, p.kind, p.display_name, p.issuer, p.scopes,
	p.enabled, p.sort_order, p.client_secret_enc,
	COALESCE((
		SELECT pr.value FROM _property pr
		WHERE pr.key = 'auth.provider.' || p.slug || '.client_id'
		LIMIT 1
	), ''),
	COALESCE((
		SELECT pr.value FROM _property pr
		WHERE pr.key = 'auth.provider.' || p.slug || '.team_id'
		LIMIT 1
	), ''),
	COALESCE((
		SELECT pr.value FROM _property pr
		WHERE pr.key = 'auth.provider.' || p.slug || '.key_id'
		LIMIT 1
	), '')`

// AuthProviderClientIDPropertyKey is the _property key holding a provider's
// client id. Exported so the admin page can tell the operator where the value
// is stored, and so tests can assert on it without duplicating the format.
func AuthProviderClientIDPropertyKey(slug string) string {
	return "auth.provider." + slug + ".client_id"
}

// AuthProviderTeamIDPropertyKey and AuthProviderKeyIDPropertyKey hold Apple's
// two public identifiers, for the same reason and in the same place as the
// client id. They are empty for OIDC providers.
func AuthProviderTeamIDPropertyKey(slug string) string {
	return "auth.provider." + slug + ".team_id"
}

func AuthProviderKeyIDPropertyKey(slug string) string {
	return "auth.provider." + slug + ".key_id"
}

// ListAuthProviders returns every configured provider, enabled or not. This is
// the admin view; the login page uses ListEnabledAuthProviders so a disabled
// provider cannot be offered, and cannot be probed for existence through the
// start route.
func ListAuthProviders(ctx context.Context) ([]AuthProvider, error) {
	if Pool == nil {
		return nil, fmt.Errorf("database pool is not initialized")
	}
	rows, err := Pool.Query(ctx, `SELECT `+authProviderColumns+` FROM _auth_provider p ORDER BY p.sort_order, p.slug`)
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
	rows, err := Pool.Query(ctx, `SELECT `+authProviderColumns+` FROM _auth_provider p WHERE p.enabled ORDER BY p.sort_order, p.slug`)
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
		if err := rows.Scan(&p.Slug, &p.Kind, &p.DisplayName, &p.Issuer,
			&p.Scopes, &p.Enabled, &p.SortOrder, &secretEnc, &p.ClientID,
			&p.AppleTeamID, &p.AppleKeyID); err != nil {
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
	row := Pool.QueryRow(ctx, `SELECT `+authProviderColumns+` FROM _auth_provider p WHERE p.slug = $1`, slug)
	var p AuthProvider
	var secretEnc string
	if err := row.Scan(&p.Slug, &p.Kind, &p.DisplayName, &p.Issuer,
		&p.Scopes, &p.Enabled, &p.SortOrder, &secretEnc, &p.ClientID,
		&p.AppleTeamID, &p.AppleKeyID); err != nil {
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

// UpsertAuthProvider writes a provider: the catalog columns to _auth_provider
// and the client id to _property, in one transaction so the two cannot disagree
// about what is configured. When encryptedSecret is empty the stored secret is
// left untouched, so an admin can edit an issuer without re-typing the secret —
// and without the browser ever having held it.
func UpsertAuthProvider(ctx context.Context, p AuthProvider, encryptedSecret string) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	if err := ValidateAuthProvider(p); err != nil {
		return err
	}

	tx, err := Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := setAuthProviderProperty(ctx, tx, AuthProviderClientIDPropertyKey(p.Slug), strings.TrimSpace(p.ClientID)); err != nil {
		return err
	}
	// Only written when the caller supplied them, so editing an OIDC provider
	// cannot silently blank an Apple provider's identifiers (and vice versa).
	if strings.TrimSpace(p.AppleTeamID) != "" {
		if err := setAuthProviderProperty(ctx, tx, AuthProviderTeamIDPropertyKey(p.Slug), strings.TrimSpace(p.AppleTeamID)); err != nil {
			return err
		}
	}
	if strings.TrimSpace(p.AppleKeyID) != "" {
		if err := setAuthProviderProperty(ctx, tx, AuthProviderKeyIDPropertyKey(p.Slug), strings.TrimSpace(p.AppleKeyID)); err != nil {
			return err
		}
	}

	// One statement covers both cases: an existing row keeps its stored
	// secret because client_secret_enc is not in the SET list, and the seeded
	// rows are all in the table already, so there is no silent no-op path.
	if encryptedSecret == "" {
		if _, err := tx.Exec(ctx, `
		INSERT INTO _auth_provider (slug, kind, display_name, issuer, scopes, sort_order, _updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
		ON CONFLICT (slug) DO UPDATE SET
			kind = EXCLUDED.kind,
			display_name = EXCLUDED.display_name,
			issuer = EXCLUDED.issuer,
			scopes = EXCLUDED.scopes,
			sort_order = EXCLUDED.sort_order,
			_updated_at = NOW()
		`, p.Slug, p.Kind, p.DisplayName, p.Issuer, p.Scopes, p.SortOrder); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `
		INSERT INTO _auth_provider (slug, kind, display_name, issuer, scopes, sort_order, client_secret_enc, _updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (slug) DO UPDATE SET
			kind = EXCLUDED.kind,
			display_name = EXCLUDED.display_name,
			issuer = EXCLUDED.issuer,
			scopes = EXCLUDED.scopes,
			sort_order = EXCLUDED.sort_order,
			client_secret_enc = EXCLUDED.client_secret_enc,
			_updated_at = NOW()
		`, p.Slug, p.Kind, p.DisplayName, p.Issuer, p.Scopes, p.SortOrder, encryptedSecret); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// setAuthProviderProperty writes one runtime property. _property has no unique
// constraint on key, so this updates every row carrying the key — keeping
// duplicates consistent rather than letting the read pick a stale one — and
// inserts only when none exists.
func setAuthProviderProperty(ctx context.Context, tx pgx.Tx, key, value string) error {
	tag, err := tx.Exec(ctx, `UPDATE _property SET value = $2 WHERE key = $1`, key, value)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO _property (key, value) VALUES ($1, $2)`, key, value)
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
			if p.Kind == AuthProviderKindApple {
				return fmt.Errorf("%s cannot be enabled without a private key", p.DisplayName)
			}
			return fmt.Errorf("%s cannot be enabled without a client secret", p.DisplayName)
		}
		if p.Kind == AuthProviderKindApple && (p.AppleTeamID == "" || p.AppleKeyID == "") {
			return fmt.Errorf("%s cannot be enabled without a team id and key id", p.DisplayName)
		}
	}
	_, err := Pool.Exec(ctx, `UPDATE _auth_provider SET enabled = $2, _updated_at = NOW() WHERE slug = $1`, slug, enabled)
	return err
}

// DeleteAuthProvider removes a provider row and its client id property. Provider
// identities already bound to users live in _user_identity (issue #389) and are
// not deleted here: the accounts remain, they just lose that way in.
func DeleteAuthProvider(ctx context.Context, slug string) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	tx, err := Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `DELETE FROM _auth_provider WHERE slug = $1`, slug); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM _property WHERE key = ANY($1)`, []string{
		AuthProviderClientIDPropertyKey(slug),
		AuthProviderTeamIDPropertyKey(slug),
		AuthProviderKeyIDPropertyKey(slug),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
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
