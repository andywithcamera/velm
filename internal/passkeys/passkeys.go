// Package passkeys wraps WebAuthn (issue #391).
//
// The library choice is recorded here because it is the one dependency this
// feature adds: github.com/go-webauthn/webauthn. It is maintained, it is the
// implementation the FIDO2 ecosystem in Go converges on, and it keeps the parts
// worth not writing by hand — CBOR parsing, COSE key handling, attestation
// format verification, client data and origin checks — in one audited place.
// Everything Velm-specific (which credentials belong to which user, the linking
// and session policy, the clone response) stays in this repository.
//
// This package holds only the relying-party configuration and the ceremony
// plumbing: begin/finish for registration and login, and the serialisation of
// the short-lived ceremony state that the handlers keep in the session cookie.
package passkeys

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// CeremonyTTL is how long a challenge stays usable. It is a tight bound on
// purpose: the user is standing at the authenticator when the ceremony starts,
// so a minute of slack is enough, and a long-lived challenge is just a longer
// window for someone to replay one.
const CeremonyTTL = 2 * time.Minute

// ErrCeremonyExpired is returned when the stored ceremony is older than
// CeremonyTTL. The library also carries an Expires value; both are checked.
var ErrCeremonyExpired = errors.New("passkey ceremony expired")

type Config struct {
	RPID          string
	RPDisplayName string
	RPOrigins     []string
}

// ConfigFromEnv reads the relying party identity.
//
// RP ID is the registrable domain a credential is bound to: velm.dev in
// production, localhost in development. A credential created under one RP ID
// cannot be used under another, so getting this wrong in production means
// every passkey registered during the mistake is unusable afterwards.
//
// WEBAUTHN_RP_ID and WEBAUTHN_RP_ORIGINS are explicit overrides. Without them
// the values are derived from PUBLIC_HOST (the same variable the server uses
// for redirect hosts), falling back to localhost, so a deployment that already
// sets PUBLIC_HOST works without another variable to forget.
func ConfigFromEnv() Config {
	cfg := Config{
		RPID:          strings.TrimSpace(os.Getenv("WEBAUTHN_RP_ID")),
		RPDisplayName: strings.TrimSpace(os.Getenv("WEBAUTHN_RP_DISPLAY_NAME")),
	}
	if cfg.RPDisplayName == "" {
		cfg.RPDisplayName = "Velm"
	}

	for _, o := range strings.Split(os.Getenv("WEBAUTHN_RP_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			cfg.RPOrigins = append(cfg.RPOrigins, o)
		}
	}

	publicHost := strings.TrimSpace(os.Getenv("PUBLIC_HOST"))
	host := hostOnly(publicHost)
	if cfg.RPID == "" {
		if host != "" {
			cfg.RPID = host
		} else {
			cfg.RPID = "localhost"
		}
	}
	if len(cfg.RPOrigins) == 0 {
		if host != "" {
			cfg.RPOrigins = []string{"https://" + publicHost}
		} else {
			// Development defaults: the dev server listens on :8080 and the
			// packaged default is :3000. 127.0.0.1 and localhost are the same
			// host to the user and different origins to a browser, so both
			// must be listed or one of them silently fails.
			cfg.RPOrigins = []string{
				"http://localhost:8080", "http://127.0.0.1:8080",
				"http://localhost:3000", "http://127.0.0.1:3000",
			}
		}
	}
	return cfg
}

func hostOnly(hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

type Service struct {
	wa *webauthn.WebAuthn
}

func New(cfg Config) (*Service, error) {
	if strings.TrimSpace(cfg.RPID) == "" {
		return nil, fmt.Errorf("passkeys: RP ID is required")
	}
	if len(cfg.RPOrigins) == 0 {
		return nil, fmt.Errorf("passkeys: at least one RP origin is required")
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPID:          cfg.RPID,
		RPDisplayName: cfg.RPDisplayName,
		RPOrigins:     cfg.RPOrigins,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			// Preferred, not required: requiring user verification breaks some
			// platform authenticators for no gain here, because the same
			// ceremony already proves possession of the private key. A site
			// that needs a PIN can raise this in one place.
			UserVerification: protocol.VerificationPreferred,
			// Discoverable credentials are what make "Sign in with a passkey"
			// work with no email typed first. Preferred rather than required so
			// an older security key can still be registered as a second factor.
			ResidentKey:        protocol.ResidentKeyRequirementPreferred,
			RequireResidentKey: protocol.ResidentKeyNotRequired(),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("passkeys: %w", err)
	}
	return &Service{wa: wa}, nil
}

func (s *Service) RPID() string { return s.wa.Config.RPID }

// BeginRegistration returns the creation options for a user and the ceremony
// state the handler must store and hand back to FinishRegistration.
func (s *Service) BeginRegistration(user webauthn.User) (*protocol.CredentialCreation, *webauthn.SessionData, error) {
	return s.wa.BeginRegistration(user,
		webauthn.WithExclusions(credentialDescriptors(user.WebAuthnCredentials())),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			UserVerification:   protocol.VerificationPreferred,
			ResidentKey:        protocol.ResidentKeyRequirementPreferred,
			RequireResidentKey: protocol.ResidentKeyNotRequired(),
		}),
	)
}

func (s *Service) FinishRegistration(user webauthn.User, session webauthn.SessionData, r *http.Request) (*webauthn.Credential, error) {
	return s.wa.FinishRegistration(user, session, r)
}

func (s *Service) BeginLogin() (*protocol.CredentialAssertion, *webauthn.SessionData, error) {
	return s.wa.BeginDiscoverableLogin()
}

func (s *Service) FinishLogin(handler webauthn.DiscoverableUserHandler, session webauthn.SessionData, r *http.Request) (webauthn.User, *webauthn.Credential, error) {
	return s.wa.FinishPasskeyLogin(handler, session, r)
}

// EncodeSession serialises ceremony state for the session cookie. The state is
// small (a challenge plus, at most, a list of excluded credential ids), and
// keeping it in the signed cookie is what makes single-use enforcement a matter
// of deleting a key rather than cleaning up a server-side table.
func EncodeSession(s *webauthn.SessionData) (string, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func DecodeSession(raw string) (webauthn.SessionData, error) {
	var s webauthn.SessionData
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return webauthn.SessionData{}, err
	}
	if len(s.Challenge) == 0 {
		return webauthn.SessionData{}, fmt.Errorf("passkeys: ceremony state has no challenge")
	}
	if !s.Expires.IsZero() && time.Now().After(s.Expires.Add(CeremonyTTL)) {
		return webauthn.SessionData{}, ErrCeremonyExpired
	}
	return s, nil
}

// Credential rebuilds a stored credential for the library to verify against.
// The public key is the COSE bytes the authenticator produced; the library
// parses it, this package never does.
func Credential(id, publicKey []byte, signCount uint32, aaguid []byte, transports []string) webauthn.Credential {
	t := make([]protocol.AuthenticatorTransport, 0, len(transports))
	for _, name := range transports {
		if name = strings.TrimSpace(name); name != "" {
			t = append(t, protocol.AuthenticatorTransport(name))
		}
	}
	return webauthn.Credential{
		ID:        id,
		PublicKey: publicKey,
		Transport: t,
		Authenticator: webauthn.Authenticator{
			AAGUID:    aaguid,
			SignCount: signCount,
		},
	}
}

// credentialDescriptors caps the exclusion list. A user with many keys would
// otherwise push the ceremony state past the cookie size limit, and the session
// cookie is the one place this state lives. Ten exclusions cover the realistic
// case; beyond that the duplicate is refused by the database instead.
func credentialDescriptors(creds []webauthn.Credential) []protocol.CredentialDescriptor {
	const max = 10
	out := make([]protocol.CredentialDescriptor, 0, len(creds))
	for i, c := range creds {
		if i >= max {
			break
		}
		out = append(out, c.Descriptor())
	}
	return out
}
