package oidc

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
)

// readRandom fills b from the platform CSPRNG. Wrapped so the package has a
// single place where randomness enters, and so tests can see it is not math/rand.
func readRandom(b []byte) (int, error) {
	return rand.Read(b)
}

// rsaPublicKey rebuilds an RSA public key from the base64url modulus and
// exponent of a JWKS entry. Any malformed value is an error, never a zero key:
// a zero modulus would make every signature check vacuous.
func rsaPublicKey(nB64, eB64 string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(nB64)
	if err != nil {
		return nil, fmt.Errorf("bad modulus: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eB64)
	if err != nil {
		return nil, fmt.Errorf("bad exponent: %w", err)
	}
	n := new(big.Int).SetBytes(nBytes)
	e := new(big.Int).SetBytes(eBytes)
	if n.Sign() <= 0 {
		return nil, fmt.Errorf("non-positive modulus")
	}
	if !e.IsInt64() || e.Int64() <= 1 || e.Int64() > 1<<31 {
		return nil, fmt.Errorf("unreasonable exponent")
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}
