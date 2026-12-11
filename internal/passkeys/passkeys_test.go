package passkeys

import (
	"strings"
	"testing"
)

// RP ID and origin are the two values that silently break every passkey when
// wrong: a credential is bound to the RP ID forever, and an origin that is not
// listed refuses a valid ceremony. These tests pin the resolution order.

func TestConfigFromEnvExplicitWins(t *testing.T) {
	t.Setenv("WEBAUTHN_RP_ID", "velm.dev")
	t.Setenv("WEBAUTHN_RP_ORIGINS", "https://velm.dev, https://www.velm.dev")
	t.Setenv("WEBAUTHN_RP_DISPLAY_NAME", "Velm")
	t.Setenv("PUBLIC_HOST", "ignored.example")

	cfg := ConfigFromEnv()
	if cfg.RPID != "velm.dev" {
		t.Fatalf("RPID = %q", cfg.RPID)
	}
	if len(cfg.RPOrigins) != 2 || cfg.RPOrigins[1] != "https://www.velm.dev" {
		t.Fatalf("origins = %#v", cfg.RPOrigins)
	}
	if cfg.RPDisplayName != "Velm" {
		t.Fatalf("display name = %q", cfg.RPDisplayName)
	}
}

func TestConfigFromEnvDerivesFromPublicHost(t *testing.T) {
	t.Setenv("WEBAUTHN_RP_ID", "")
	t.Setenv("WEBAUTHN_RP_ORIGINS", "")
	t.Setenv("WEBAUTHN_RP_DISPLAY_NAME", "")
	t.Setenv("PUBLIC_HOST", "velm.dev")

	cfg := ConfigFromEnv()
	if cfg.RPID != "velm.dev" {
		t.Fatalf("RPID = %q, want the host without a port", cfg.RPID)
	}
	if len(cfg.RPOrigins) != 1 || cfg.RPOrigins[0] != "https://velm.dev" {
		t.Fatalf("origins = %#v", cfg.RPOrigins)
	}
	if cfg.RPDisplayName != "Velm" {
		t.Fatalf("display name = %q", cfg.RPDisplayName)
	}
}

func TestConfigFromEnvLocalDefaults(t *testing.T) {
	for _, name := range []string{"WEBAUTHN_RP_ID", "WEBAUTHN_RP_ORIGINS", "PUBLIC_HOST"} {
		t.Setenv(name, "")
	}
	cfg := ConfigFromEnv()
	if cfg.RPID != "localhost" {
		t.Fatalf("RPID = %q, want localhost", cfg.RPID)
	}
	joined := strings.Join(cfg.RPOrigins, ",")
	for _, want := range []string{"http://localhost:8080", "http://127.0.0.1:8080"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("origins %q do not include %q", joined, want)
		}
	}
}

func TestNewRejectsIncompleteConfig(t *testing.T) {
	if _, err := New(Config{RPID: "velm.dev"}); err == nil {
		t.Fatal("a relying party with no origin was accepted")
	}
	if _, err := New(Config{RPID: "velm.dev", RPOrigins: []string{"https://velm.dev"}}); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
}

func TestSessionRoundTripRejectsEmptyChallenge(t *testing.T) {
	if _, err := DecodeSession(`{"challenge":""}`); err == nil {
		t.Fatal("a ceremony state with no challenge decoded")
	}
	if _, err := DecodeSession("not json"); err == nil {
		t.Fatal("garbage ceremony state decoded")
	}
}
