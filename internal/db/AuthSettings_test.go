package db

import (
	"context"
	"reflect"
	"testing"
)

// TestDefaultAuthSettingsFailsClosed states the contract the whole auth
// programme leans on: an instance whose settings rows are missing must be
// closed to self-signup and open only to the credentials that already exist.
func TestDefaultAuthSettingsFailsClosed(t *testing.T) {
	d := DefaultAuthSettings()
	if d.SignupEnabled {
		t.Error("signup defaults to enabled; a missing row must never open registration")
	}
	if !d.PasswordLoginEnabled {
		t.Error("password login defaults to disabled; existing users would be locked out")
	}
	if d.PasskeyLoginEnabled {
		t.Error("passkey login defaults to enabled although nothing can register a passkey yet")
	}
	if !d.SignupRequireEmailVerification {
		t.Error("email verification defaults to off")
	}
	if len(d.SignupAllowedDomains) != 0 || d.SignupDefaultRole != "" {
		t.Errorf("defaults carry domain or role state: %+v", d)
	}
}

// TestDomainAllowedIsExactMatch pins the allowlist comparison. A suffix match
// would let anyone who owns evil-example.com register on an example.com list.
func TestDomainAllowedIsExactMatch(t *testing.T) {
	allowed := []string{"example.com", "example.org"}

	cases := []struct {
		email string
		want  bool
	}{
		{"someone@example.com", true},
		{"Someone@Example.COM", true},
		{"someone@example.org", true},
		{"someone@evil-example.com", false},
		{"someone@example.com.evil.net", false},
		{"someone@sub.example.com", false},
		{"someone@example.co", false},
		{"not-an-email", false},
		{"someone@", false},
		{"", false},
	}
	for _, c := range cases {
		if got := DomainAllowed(c.email, allowed); got != c.want {
			t.Errorf("DomainAllowed(%q) = %v, want %v", c.email, got, c.want)
		}
	}
}

// TestDomainAllowedEmptyListAllowsAny records the documented meaning of an
// empty allowlist. It is a decision, not a fallback: an instance with no
// domain restriction still has signup_enabled as its gate.
func TestDomainAllowedEmptyListAllowsAny(t *testing.T) {
	if !DomainAllowed("anyone@wherever.test", nil) {
		t.Error("empty allowlist refused a registration; empty means any domain")
	}
}

func TestNormalizeDomainList(t *testing.T) {
	in := []string{" Example.COM ", "@example.org", "example.com", "", "  ", "third.example"}
	want := []string{"example.com", "example.org", "third.example"}
	if got := normalizeDomainList(in); !reflect.DeepEqual(got, want) {
		t.Errorf("normalizeDomainList = %#v, want %#v", got, want)
	}
}

// TestValidateAuthSettingsRejectsBadDomains runs the validator without a
// database: a malformed domain must be refused before anything is written.
func TestValidateAuthSettingsRejectsBadDomains(t *testing.T) {
	bad := []string{
		"https://example.com",
		"example.com/path",
		"*.example.com",
		"example",
		"exa mple.com",
	}
	for _, d := range bad {
		s := DefaultAuthSettings()
		s.SignupAllowedDomains = []string{d}
		// A nil Pool is fine here: ValidateAuthSettings only touches the
		// database to look up the default role, and only when one is set.
		if err := ValidateAuthSettings(context.Background(), s); err == nil {
			t.Errorf("ValidateAuthSettings accepted %q", d)
		}
	}
}

func TestValidateAuthProvider(t *testing.T) {
	ok := AuthProvider{
		Slug:        "okta-eu",
		Kind:        AuthProviderKindOIDC,
		DisplayName: "Okta EU",
		Issuer:      "https://example.okta.com",
	}
	if err := ValidateAuthProvider(ok); err != nil {
		t.Fatalf("valid provider rejected: %v", err)
	}

	cases := map[string]func(*AuthProvider){
		"slug with capitals":  func(p *AuthProvider) { p.Slug = "Okta" },
		"slug with a path":    func(p *AuthProvider) { p.Slug = "okta/eu" },
		"unknown kind":        func(p *AuthProvider) { p.Kind = "saml" },
		"no display name":     func(p *AuthProvider) { p.DisplayName = " " },
		"plain-http issuer":   func(p *AuthProvider) { p.Issuer = "http://example.okta.com" },
		"oidc without issuer": func(p *AuthProvider) { p.Issuer = "" },
	}
	for name, mutate := range cases {
		p := ok
		mutate(&p)
		if err := ValidateAuthProvider(p); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
