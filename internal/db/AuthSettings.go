package db

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Keys of the _auth_setting table. Every reader goes through LoadAuthSettings,
// which applies the default below when a key is missing. Defaults matter: an
// instance that lost a row must fail closed on signup rather than opening the
// door because a SELECT came back empty.
const (
	AuthSettingSignupEnabled                  = "signup_enabled"
	AuthSettingPasswordLoginEnabled           = "password_login_enabled"
	AuthSettingPasskeyLoginEnabled            = "passkey_login_enabled" // #nosec G101 -- a settings key name, not a credential
	AuthSettingSignupAllowedDomains           = "signup_allowed_domains"
	AuthSettingSignupDefaultRole              = "signup_default_role"
	AuthSettingSignupRequireEmailVerification = "signup_require_email_verification"
)

// AuthSettings is the whole configuration as the application reads it. The
// struct is the contract: a caller never sees a key/value pair, so a typo in a
// key name cannot silently produce a zero-value switch that reads as "off" in
// one place and "on" in another.
type AuthSettings struct {
	SignupEnabled                  bool
	PasswordLoginEnabled           bool
	PasskeyLoginEnabled            bool
	SignupAllowedDomains           []string
	SignupDefaultRole              string
	SignupRequireEmailVerification bool
}

// DefaultAuthSettings is what an unstored key means.
func DefaultAuthSettings() AuthSettings {
	return AuthSettings{
		SignupEnabled:                  false,
		PasswordLoginEnabled:           true,
		PasskeyLoginEnabled:            false,
		SignupAllowedDomains:           []string{},
		SignupDefaultRole:              "",
		SignupRequireEmailVerification: true,
	}
}

// LoadAuthSettings reads every setting in one query and overlays it on the
// defaults. A key that is present but cannot be decoded is an error, not a
// silent default: that is a corrupt row, and guessing which way it pointed is
// how an instance ends up with signup enabled by accident.
func LoadAuthSettings(ctx context.Context) (AuthSettings, error) {
	out := DefaultAuthSettings()
	if Pool == nil {
		return out, fmt.Errorf("database pool is not initialized")
	}

	rows, err := Pool.Query(ctx, `SELECT key, value FROM _auth_setting`)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return out, err
		}
		if err := applyAuthSetting(&out, key, raw); err != nil {
			return out, err
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.SignupAllowedDomains = normalizeDomainList(out.SignupAllowedDomains)
	return out, nil
}

func applyAuthSetting(s *AuthSettings, key string, raw []byte) error {
	switch key {
	case AuthSettingSignupEnabled:
		return json.Unmarshal(raw, &s.SignupEnabled)
	case AuthSettingPasswordLoginEnabled:
		return json.Unmarshal(raw, &s.PasswordLoginEnabled)
	case AuthSettingPasskeyLoginEnabled:
		return json.Unmarshal(raw, &s.PasskeyLoginEnabled)
	case AuthSettingSignupAllowedDomains:
		if err := json.Unmarshal(raw, &s.SignupAllowedDomains); err != nil {
			return err
		}
	case AuthSettingSignupDefaultRole:
		return json.Unmarshal(raw, &s.SignupDefaultRole)
	case AuthSettingSignupRequireEmailVerification:
		return json.Unmarshal(raw, &s.SignupRequireEmailVerification)
	}
	// Unknown keys are left alone: an older build must not fail to read the
	// configuration written by a newer one.
	return nil
}

// SaveAuthSettings writes the whole struct in one transaction and validates
// first. The lockout guard is part of validation, so a configuration that would
// leave nobody able to sign in is refused at the write, not discovered later
// at the login page.
func SaveAuthSettings(ctx context.Context, s AuthSettings) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	s.SignupAllowedDomains = normalizeDomainList(s.SignupAllowedDomains)
	if err := ValidateAuthSettings(ctx, s); err != nil {
		return err
	}

	pairs := []struct {
		key   string
		value any
	}{
		{AuthSettingSignupEnabled, s.SignupEnabled},
		{AuthSettingPasswordLoginEnabled, s.PasswordLoginEnabled},
		{AuthSettingPasskeyLoginEnabled, s.PasskeyLoginEnabled},
		{AuthSettingSignupAllowedDomains, s.SignupAllowedDomains},
		{AuthSettingSignupDefaultRole, s.SignupDefaultRole},
		{AuthSettingSignupRequireEmailVerification, s.SignupRequireEmailVerification},
	}

	tx, err := Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after commit is a no-op

	for _, p := range pairs {
		raw, err := json.Marshal(p.value)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO _auth_setting (key, value, _updated_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, _updated_at = NOW()
		`, p.key, raw); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ValidateAuthSettings applies the rules the table itself cannot express.
func ValidateAuthSettings(ctx context.Context, s AuthSettings) error {
	for _, d := range s.SignupAllowedDomains {
		if !domainPattern.MatchString(d) {
			return fmt.Errorf("%q is not a bare domain; write it as example.com, without a scheme, path or wildcard", d)
		}
	}

	role := strings.TrimSpace(s.SignupDefaultRole)
	if role != "" {
		if Pool != nil {
			var exists bool
			if err := Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM _role WHERE name = $1)`, role).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("default role %q does not exist", role)
			}
		}
	}

	if !s.PasswordLoginEnabled {
		// Turning off password login is allowed only while something else can
		// still authenticate people. At this point in the programme that means
		// an enabled external provider; passkeys (issue #391) add a second
		// case here once _user_credential exists.
		n, err := CountEnabledAuthProviders(ctx)
		if err != nil {
			return err
		}
		if n == 0 && !s.PasskeyLoginEnabled {
			return fmt.Errorf("cannot disable password sign-in: no identity provider is enabled and passkeys are off, so nobody could sign in")
		}
	}
	return nil
}

var domainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// normalizeDomainList lowercases, trims and de-duplicates, so a comparison at
// signup is an exact string match rather than a small parsing problem.
func normalizeDomainList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(d))
		d = strings.TrimPrefix(d, "@")
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// DomainAllowed reports whether an email may register, given the allowlist. An
// empty list means any domain. The match is on the exact domain after the last
// @, never a suffix: "evil-example.com" must not pass because the list holds
// "example.com".
func DomainAllowed(email string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return false
	}
	domain := strings.ToLower(strings.TrimSpace(email[at+1:]))
	for _, a := range allowed {
		if a == domain {
			return true
		}
	}
	return false
}
