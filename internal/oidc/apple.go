package oidc

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// AppleIssuer is the only issuer Apple asserts identities under.
const AppleIssuer = "https://appleid.apple.com"

// AppleSecretTTL is how long a minted client secret stays valid.
//
// Apple permits up to six months. Five minutes is deliberate: a client secret
// that leaks from a log or a crashed process is worthless almost immediately,
// and minting costs one ECDSA signature on a value already in memory. The only
// cost is that no part of the flow may cache it beyond a single exchange.
const AppleSecretTTL = 5 * time.Minute

// AppleClientSecret mints the client secret Apple requires.
//
// This is the defining quirk of Sign in with Apple: there is no secret string
// to paste into a settings page. The "client secret" is a short-lived ES256 JWT
// that the client signs with the private key Apple issued, and which Apple
// verifies on every token exchange.
func AppleClientSecret(teamID, keyID, clientID string, key *ecdsa.PrivateKey, now time.Time) (string, error) {
	if key == nil {
		return "", errors.New("oidc: apple key is missing")
	}
	if teamID == "" || keyID == "" || clientID == "" {
		return "", errors.New("oidc: apple team id, key id and client id are all required")
	}
	claims := jwt.MapClaims{
		"iss": teamID,
		"iat": now.Unix(),
		"exp": now.Add(AppleSecretTTL).Unix(),
		"aud": AppleIssuer,
		"sub": clientID,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = keyID
	signed, err := tok.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("oidc: sign apple client secret: %w", err)
	}
	return signed, nil
}

// ParseApplePrivateKey reads the .p8 file Apple lets you download once.
//
// Both shapes are accepted because the file has been issued as PKCS#8 since
// Apple moved to ECDSA, but operators paste older blocks from their notes and a
// confusing parse error is a bad first experience with an otherwise simple
// setup. Anything that is not an elliptic-curve key is refused: Apple only ever
// signs with P-256, and accepting an RSA key here would fail later, at the
// exchange, where the error is harder to act on.
func ParseApplePrivateKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("oidc: the Apple key is not PEM — paste the whole .p8 file, including the BEGIN and END lines")
	}
	var parsed any
	var err error
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		parsed, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("oidc: unexpected PEM block %q — expected the .p8 private key file", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("oidc: parse Apple key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("oidc: the Apple key is %T, not an elliptic-curve key", parsed)
	}
	if key.Curve.Params().Name != "P-256" {
		return nil, fmt.Errorf("oidc: the Apple key uses curve %s; Apple requires P-256", key.Curve.Params().Name)
	}
	return key, nil
}
