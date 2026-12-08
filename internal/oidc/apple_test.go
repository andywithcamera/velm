package oidc

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testAppleKey(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestAppleClientSecretIsValidES256WithAppleClaims(t *testing.T) {
	key, _ := testAppleKey(t)
	now := time.Unix(1_800_000_000, 0)

	secret, err := AppleClientSecret("TEAM123456", "KEY7890123", "dev.velm.signin", key, now)
	if err != nil {
		t.Fatalf("mint secret: %v", err)
	}

	// Apple verifies against the key whose id is in the header, so parse the
	// way Apple does and assert on the header rather than trusting our own code.
	parsed, err := jwt.Parse(secret, func(tok *jwt.Token) (any, error) {
		if tok.Method.Alg() != "ES256" {
			t.Fatalf("signed with %s, Apple requires ES256", tok.Method.Alg())
		}
		return &key.PublicKey, nil
	})
	if err != nil {
		t.Fatalf("apple would reject this secret: %v", err)
	}
	if !parsed.Valid {
		t.Fatal("token did not validate")
	}
	if got := parsed.Header["kid"]; got != "KEY7890123" {
		t.Fatalf("kid = %v, want the key id", got)
	}

	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatal("unexpected claims type")
	}
	if got := claims["iss"]; got != "TEAM123456" {
		t.Fatalf("iss = %v, want the Team ID", got)
	}
	if got := claims["sub"]; got != "dev.velm.signin" {
		t.Fatalf("sub = %v, want the Services ID", got)
	}
	if got := claims["aud"]; got != AppleIssuer {
		t.Fatalf("aud = %v, want %s", got, AppleIssuer)
	}
	// Apple rejects a secret whose lifetime exceeds six months. Ours is short
	// by design; assert the bound rather than the exact value so a deliberate
	// change to the TTL does not break the test.
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		t.Fatalf("no exp claim: %v", err)
	}
	if maxLifetime := now.Add(180 * 24 * time.Hour); exp.After(maxLifetime) {
		t.Fatalf("secret expires %s, past Apple's six-month maximum", exp.Sub(now))
	}
	if exp.Sub(now) > time.Hour {
		t.Fatalf("secret lives %s; it is minted per exchange and should be short", exp.Sub(now))
	}
}

func TestAppleClientSecretRefusesMissingIdentifiers(t *testing.T) {
	key, _ := testAppleKey(t)
	cases := []struct{ team, keyID, client string }{
		{"", "KEY", "client"},
		{"TEAM", "", "client"},
		{"TEAM", "KEY", ""},
	}
	for _, c := range cases {
		if _, err := AppleClientSecret(c.team, c.keyID, c.client, key, time.Now()); err == nil {
			t.Fatalf("accepted team=%q key=%q client=%q", c.team, c.keyID, c.client)
		}
	}
	if _, err := AppleClientSecret("TEAM", "KEY", "client", nil, time.Now()); err == nil {
		t.Fatal("accepted a nil key")
	}
}

func TestParseApplePrivateKeyRoundTripsTheP8File(t *testing.T) {
	key, pemBytes := testAppleKey(t)
	got, err := ParseApplePrivateKey(pemBytes)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.D.Cmp(key.D) != 0 {
		t.Fatal("parsed a different key")
	}
}

func TestParseApplePrivateKeyRejectsWhatAppleNeverIssues(t *testing.T) {
	// A truncated paste is the common real failure: an operator copies the
	// base64 body without the BEGIN/END lines, or copies only part of it.
	_, pemBytes := testAppleKey(t)
	bodyOnly := strings.Join(strings.Split(string(pemBytes), "\n")[1:3], "\n")
	if _, err := ParseApplePrivateKey([]byte(bodyOnly)); err == nil {
		t.Fatal("accepted a .p8 without its PEM header")
	}

	rsaKey, err := rsaTestKey()
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	if _, err := ParseApplePrivateKey(rsaKey); err == nil {
		t.Fatal("accepted an RSA key; Apple signs with P-256 only")
	}

	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("p384 key: %v", err)
	}
	der384, err := x509.MarshalPKCS8PrivateKey(p384)
	if err != nil {
		t.Fatalf("marshal p384: %v", err)
	}
	p384PEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der384})
	if _, err := ParseApplePrivateKey(p384PEM); err == nil {
		t.Fatal("accepted a P-384 key; Apple requires P-256")
	}
}

// rsaTestKey returns an RSA key in PEM, the shape an operator might paste if
// they used a tool that converted the .p8 by mistake.
func rsaTestKey() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
