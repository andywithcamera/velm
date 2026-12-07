package db

import (
	"context"
	"os"
	"strings"
	"testing"
)

// The auth configuration is the difference between an instance that admits
// strangers and one that does not, so these tests run against a real Postgres:
// the migration, the JSONB round-trip, the upsert semantics and the lockout
// guard are all things a fake pool would not exercise.

func connectAuthTestDB(t *testing.T) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres integration test")
	}
	t.Setenv("DATABASE_URL", url)
	os.Setenv("DATABASE_URL", url) //nolint:errcheck // parallel with Setenv, same process
	if err := ConnectToDB(); err != nil {
		t.Fatalf("ConnectToDB: %v", err)
	}
	t.Cleanup(CloseDB)
	if err := RunMigrations(context.Background()); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
}

// resetSeededAuthProviders returns the three seeded providers to the state
// 108_auth_settings.sql leaves them in. Called at the start of a test as well
// as in cleanup: a test that only passes on a database another test has not
// touched is not evidence about the database a developer is working on.
func resetSeededAuthProviders(t *testing.T) {
	t.Helper()
	if _, err := Pool.Exec(context.Background(), `
		UPDATE _auth_provider SET enabled = FALSE, client_id = '', client_secret_enc = ''
		WHERE slug IN ('google', 'microsoft', 'apple')`); err != nil {
		t.Fatalf("reset seeded providers: %v", err)
	}
}

// TestAuthSettingsDefaultsAndRoundTrip: a migrated database reads the seeded
// defaults, a saved change is what comes back, and the domain list survives
// normalization in a form a later comparison can use.
func TestAuthSettingsDefaultsAndRoundTrip(t *testing.T) {
	connectAuthTestDB(t)
	ctx := context.Background()

	// Put the rows back to the seeded state first, so the test does not depend
	// on the order another test ran in.
	if _, err := Pool.Exec(ctx, `DELETE FROM _auth_setting`); err != nil {
		t.Fatalf("reset _auth_setting: %v", err)
	}
	got, err := LoadAuthSettings(ctx)
	if err != nil {
		t.Fatalf("LoadAuthSettings on an empty table: %v", err)
	}
	want := DefaultAuthSettings()
	if got.SignupEnabled != want.SignupEnabled ||
		got.PasswordLoginEnabled != want.PasswordLoginEnabled ||
		got.PasskeyLoginEnabled != want.PasskeyLoginEnabled ||
		got.SignupRequireEmailVerification != want.SignupRequireEmailVerification {
		t.Fatalf("empty table did not read as defaults: got %+v, want %+v", got, want)
	}

	saved := AuthSettings{
		SignupEnabled:                  true,
		PasswordLoginEnabled:           true,
		PasskeyLoginEnabled:            true,
		SignupAllowedDomains:           []string{" Example.COM", "example.org", "example.com"},
		SignupDefaultRole:              "",
		SignupRequireEmailVerification: false,
	}
	if err := SaveAuthSettings(ctx, saved); err != nil {
		t.Fatalf("SaveAuthSettings: %v", err)
	}

	got, err = LoadAuthSettings(ctx)
	if err != nil {
		t.Fatalf("LoadAuthSettings after save: %v", err)
	}
	if !got.SignupEnabled || !got.PasskeyLoginEnabled || got.SignupRequireEmailVerification {
		t.Errorf("boolean switches did not survive the round-trip: %+v", got)
	}
	if strings.Join(got.SignupAllowedDomains, ",") != "example.com,example.org" {
		t.Errorf("domains = %#v, want normalized and de-duplicated", got.SignupAllowedDomains)
	}
}

// TestAuthSettingsLockoutGuard: password sign-in may not be turned off while
// nothing else can authenticate anyone. This is the difference between a
// configuration mistake and an instance nobody can log in to.
func TestAuthSettingsLockoutGuard(t *testing.T) {
	connectAuthTestDB(t)
	ctx := context.Background()

	resetSeededAuthProviders(t)
	t.Cleanup(func() {
		resetSeededAuthProviders(t)
		_, _ = Pool.Exec(context.Background(), `UPDATE _auth_setting SET value = 'true'::jsonb WHERE key = 'password_login_enabled'`)
	})

	if _, err := Pool.Exec(ctx, `UPDATE _auth_provider SET enabled = FALSE`); err != nil {
		t.Fatalf("disable providers: %v", err)
	}

	lockedOut := DefaultAuthSettings()
	lockedOut.PasswordLoginEnabled = false
	lockedOut.PasskeyLoginEnabled = false
	if err := SaveAuthSettings(ctx, lockedOut); err == nil {
		t.Fatal("password login was disabled with no provider and no passkey: everyone is locked out")
	} else if !strings.Contains(err.Error(), "nobody could sign in") {
		t.Errorf("refusal does not explain itself: %v", err)
	}

	// A fully configured, enabled provider makes it a legitimate change.
	if _, err := Pool.Exec(ctx, `
		UPDATE _auth_provider SET client_id = 'client-abc', client_secret_enc = 'ciphertext',
		       enabled = TRUE WHERE slug = 'google'`); err != nil {
		t.Fatalf("configure google: %v", err)
	}
	if err := SaveAuthSettings(ctx, lockedOut); err != nil {
		t.Fatalf("password login refused while an enabled provider exists: %v", err)
	}

	// Passkeys count as a second method even with every provider off.
	if _, err := Pool.Exec(ctx, `UPDATE _auth_provider SET enabled = FALSE`); err != nil {
		t.Fatalf("disable providers again: %v", err)
	}
	passkeyOnly := lockedOut
	passkeyOnly.PasskeyLoginEnabled = true
	if err := SaveAuthSettings(ctx, passkeyOnly); err != nil {
		t.Fatalf("password login refused with passkeys enabled: %v", err)
	}
}

// TestAuthProviderLifecycle: seeded rows are disabled, enabling requires a
// client id and a secret, the secret is never returned, and editing without a
// secret keeps the stored one.
func TestAuthProviderLifecycle(t *testing.T) {
	connectAuthTestDB(t)
	ctx := context.Background()

	resetSeededAuthProviders(t)
	t.Cleanup(func() {
		_, _ = Pool.Exec(context.Background(), `DELETE FROM _auth_provider WHERE slug LIKE 'test-%'`)
		resetSeededAuthProviders(t)
	})

	seeded, err := GetAuthProvider(ctx, "google")
	if err != nil {
		t.Fatalf("seeded google provider missing after migration: %v", err)
	}
	if seeded.Enabled {
		t.Error("seeded provider is enabled; an upgrade must not open a sign-in route nobody configured")
	}
	if seeded.HasSecret || seeded.SecretFingerprint != "" {
		t.Error("seeded provider carries a secret")
	}

	// Enable refuses a provider with no client id and no secret.
	if err := SetAuthProviderEnabled(ctx, "google", true); err == nil {
		t.Fatal("a provider with no client id and no secret was enabled")
	}

	// This package deliberately cannot import internal/security (that package
	// imports db), so the ciphertext here is a stand-in: what is under test is
	// that db stores and returns it opaquely. The encrypt/decrypt round-trip is
	// covered at the handler level, where both packages are available.
	const enc = "stand-in-ciphertext-blob"

	p := AuthProvider{
		Slug:        "test-okta",
		Kind:        AuthProviderKindOIDC,
		DisplayName: "Test Okta",
		Issuer:      "https://test.okta.example",
		ClientID:    "client-123",
		Scopes:      "openid email profile",
		SortOrder:   40,
	}
	if err := UpsertAuthProvider(ctx, p, enc); err != nil {
		t.Fatalf("UpsertAuthProvider: %v", err)
	}

	got, err := GetAuthProvider(ctx, "test-okta")
	if err != nil {
		t.Fatalf("GetAuthProvider: %v", err)
	}
	if !got.HasSecret || got.SecretFingerprint == "" {
		t.Fatal("stored secret is not reported as present")
	}

	// The db package hands out exactly what was stored, opaquely.
	secretEnc, err := GetAuthProviderSecret(ctx, "test-okta")
	if err != nil {
		t.Fatalf("GetAuthProviderSecret: %v", err)
	}
	if secretEnc != enc {
		t.Fatalf("stored secret = %q, want the value handed in", secretEnc)
	}

	// Editing without a new secret keeps the old ciphertext.
	p.DisplayName = "Test Okta Renamed"
	p.ClientID = "client-456"
	if err := UpsertAuthProvider(ctx, p, ""); err != nil {
		t.Fatalf("UpsertAuthProvider (edit): %v", err)
	}
	after, err := GetAuthProvider(ctx, "test-okta")
	if err != nil {
		t.Fatalf("GetAuthProvider after edit: %v", err)
	}
	if !after.HasSecret || after.SecretFingerprint != got.SecretFingerprint {
		t.Error("editing a provider without a new secret changed or dropped the stored secret")
	}
	if after.ClientID != "client-456" || after.DisplayName != "Test Okta Renamed" {
		t.Errorf("edit did not apply: %+v", after)
	}

	// With both set, it enables, and it appears in the enabled list only then.
	if err := SetAuthProviderEnabled(ctx, "test-okta", true); err != nil {
		t.Fatalf("enable a fully configured provider: %v", err)
	}
	enabled, err := ListEnabledAuthProviders(ctx)
	if err != nil {
		t.Fatalf("ListEnabledAuthProviders: %v", err)
	}
	found := false
	for _, e := range enabled {
		if e.Slug == "test-okta" {
			found = true
		}
		if e.Slug == "apple" && e.Enabled {
			t.Error("apple was not enabled but appears in the enabled list")
		}
	}
	if !found {
		t.Error("enabled provider is missing from the login list")
	}

	if err := DeleteAuthProvider(ctx, "test-okta"); err != nil {
		t.Fatalf("DeleteAuthProvider: %v", err)
	}
	if _, err := GetAuthProvider(ctx, "test-okta"); err == nil {
		t.Fatal("deleted provider is still readable")
	}
}
