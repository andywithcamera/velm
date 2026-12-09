package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"velm/internal/auth"
	"velm/internal/db"

	"github.com/fxamacker/cbor/v2"
)

// Passkeys (issue #391). Real Postgres, gated on TEST_DATABASE_URL like the
// other integration tests: a skip here is a broken run, not a pass.
//
// There is no browser and no hardware authenticator in CI, so the tests carry a
// software authenticator: it generates a P-256 key, emits a real
// attestationObject (fmt "none") and signs real assertions. That is the same
// byte structure a platform authenticator produces, which is the point — the
// server-side verification, not a stub of it, is what gets exercised.

const (
	passkeyTestRPID   = "velm.test"
	passkeyTestOrigin = "http://velm.test"
)

// ---- software authenticator -------------------------------------------------

type softwareAuthenticator struct {
	key         *ecdsa.PrivateKey
	credential  []byte
	signCount   uint32
	aaguid      []byte
	transports  []string
	backupState bool
	userID      string
}

func newSoftwareAuthenticator(t *testing.T) *softwareAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	cred := make([]byte, 32)
	if _, err := rand.Read(cred); err != nil {
		t.Fatalf("credential id: %v", err)
	}
	return &softwareAuthenticator{
		key:        key,
		credential: cred,
		aaguid:     make([]byte, 16),
		transports: []string{"internal"},
	}
}

type coseKey struct {
	Kty int    `cbor:"1,keyasint"`
	Alg int    `cbor:"3,keyasint"`
	Crv int    `cbor:"-1,keyasint"`
	X   []byte `cbor:"-2,keyasint"`
	Y   []byte `cbor:"-3,keyasint"`
}

func (a *softwareAuthenticator) cosePublicKey(t *testing.T) []byte {
	t.Helper()
	raw, err := cbor.Marshal(coseKey{
		Kty: 2, Alg: -7, Crv: 1,
		X: a.key.PublicKey.X.FillBytes(make([]byte, 32)),
		Y: a.key.PublicKey.Y.FillBytes(make([]byte, 32)),
	})
	if err != nil {
		t.Fatalf("encode COSE key: %v", err)
	}
	return raw
}

// authData builds the authenticatorData blob: rpIdHash || flags || counter ||
// attestedCredentialData (registration only).
func (a *softwareAuthenticator) authData(t *testing.T, rpID string, withAttested bool) []byte {
	t.Helper()
	rpHash := sha256.Sum256([]byte(rpID))
	var buf bytes.Buffer
	buf.Write(rpHash[:])
	flags := byte(0x01 | 0x04) // user present, user verified
	if withAttested {
		flags |= 0x40 // attested credential data included
	}
	if a.backupState {
		flags |= 0x10 // backup eligibility
		flags |= 0x08 // backup state
	}
	buf.WriteByte(flags)
	_ = binary.Write(&buf, binary.BigEndian, a.signCount)
	if withAttested {
		buf.Write(a.aaguid)
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(a.credential)))
		buf.Write(a.credential)
		buf.Write(a.cosePublicKey(t))
	}
	return buf.Bytes()
}

func clientDataJSON(t *testing.T, kind, challenge, origin string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":        kind,
		"challenge":   challenge,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatalf("client data: %v", err)
	}
	return raw
}

// registrationBody produces the JSON the browser posts to .../passkeys/finish.
func (a *softwareAuthenticator) registrationBody(t *testing.T, challenge, origin, rpID string) []byte {
	t.Helper()
	cd := clientDataJSON(t, "webauthn.create", challenge, origin)
	attObj, err := cbor.Marshal(map[string]any{
		"fmt":      "none",
		"attStmt":  map[string]any{},
		"authData": a.authData(t, rpID, true),
	})
	if err != nil {
		t.Fatalf("encode attestation: %v", err)
	}
	return mustJSON(t, map[string]any{
		"id":    base64.RawURLEncoding.EncodeToString(a.credential),
		"rawId": base64.RawURLEncoding.EncodeToString(a.credential),
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cd),
			"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
			"transports":        a.transports,
		},
	})
}

// assertionBody produces the JSON the browser posts to /auth/passkey/finish.
func (a *softwareAuthenticator) assertionBody(t *testing.T, challenge, origin, rpID string, credentialID []byte) []byte {
	t.Helper()
	if credentialID == nil {
		credentialID = a.credential
	}
	cd := clientDataJSON(t, "webauthn.get", challenge, origin)
	authData := a.authData(t, rpID, false)
	cdHash := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, authData...), cdHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}
	return mustJSON(t, map[string]any{
		"id":    base64.RawURLEncoding.EncodeToString(credentialID),
		"rawId": base64.RawURLEncoding.EncodeToString(credentialID),
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cd),
			"authenticatorData": base64.RawURLEncoding.EncodeToString(authData),
			"signature":         base64.RawURLEncoding.EncodeToString(sig),
			"userHandle":        base64.RawURLEncoding.EncodeToString([]byte(a.userID)),
		},
	})
}

// userID is filled in when the credential is registered to a Velm account.
// The user handle in a real assertion is the opaque account id.
func (a *softwareAuthenticator) setUser(userID string) { a.userID = userID }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// ---- harness ----------------------------------------------------------------

type passkeyHarness struct {
	t      *testing.T
	ctx    context.Context
	userID string
	email  string
}

func newPasskeyHarness(t *testing.T) *passkeyHarness {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres integration test")
	}
	t.Setenv("DATABASE_URL", databaseURL)
	t.Setenv("WEBAUTHN_RP_ID", passkeyTestRPID)
	t.Setenv("WEBAUTHN_RP_ORIGINS", passkeyTestOrigin)
	os.Setenv("DATABASE_URL", databaseURL)

	previousPool := db.Pool
	if previousPool == nil {
		if err := db.ConnectToDB(); err != nil {
			t.Fatalf("ConnectToDB: %v", err)
		}
		t.Cleanup(func() {
			db.CloseDB()
			db.Pool = nil
		})
	}
	ctx := context.Background()
	if err := db.RunMigrations(ctx); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}

	ensureTestSessionStore()

	// Rebuild the relying party from this test's environment. The service is a
	// process-wide singleton, so a value cached by an earlier test would carry
	// a different RP ID.
	passkeyServiceOnce = sync.Once{}
	passkeyServiceVal = nil
	passkeyServiceErr = nil
	t.Cleanup(func() {
		passkeyServiceOnce = sync.Once{}
		passkeyServiceVal = nil
		passkeyServiceErr = nil
	})

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	h := &passkeyHarness{t: t, ctx: ctx, email: "passkey-" + suffix + "@example.test"}
	if err := db.Pool.QueryRow(ctx, `
		INSERT INTO _user (name, email, password_hash)
		VALUES ($1, $2, '$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy')
		RETURNING _id::text`, "Passkey Test", h.email).Scan(&h.userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user_credential WHERE user_id = $1::uuid`, h.userID)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM _user WHERE _id::text = $1`, h.userID)
	})

	// Passkey sign-in off unless a test turns it on, matching the default.
	if _, err := db.Pool.Exec(ctx, `UPDATE _auth_setting SET value = 'false'::jsonb WHERE key = 'passkey_login_enabled'`); err != nil {
		t.Fatalf("reset passkey switch: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `UPDATE _auth_setting SET value = 'false'::jsonb WHERE key = 'passkey_login_enabled'`)
	})
	return h
}

func (h *passkeyHarness) enablePasskeyLogin() {
	h.t.Helper()
	if _, err := db.Pool.Exec(h.ctx, `UPDATE _auth_setting SET value = 'true'::jsonb WHERE key = 'passkey_login_enabled'`); err != nil {
		h.t.Fatalf("enable passkey login: %v", err)
	}
}

func (h *passkeyHarness) authed(r *http.Request) *http.Request {
	return r.WithContext(auth.WithUserContext(r.Context(), h.userID, h.email, "Passkey Test", "viewer"))
}

func (h *passkeyHarness) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/settings/security/passkeys/begin", handlePasskeyRegisterBegin)
	mux.HandleFunc("/settings/security/passkeys/finish", handlePasskeyRegisterFinish)
	mux.HandleFunc("/auth/passkey/begin", handlePasskeyLoginBegin)
	mux.HandleFunc("/auth/passkey/finish", handlePasskeyLoginFinish)
	mux.HandleFunc("/settings/security/passkeys/delete", handlePasskeyDelete)
	mux.HandleFunc("/settings/security/passkeys/rename", handlePasskeyRename)
	return mux
}

type ceremonyOptions struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"publicKey"`
}

// register runs a full registration ceremony and returns the session cookie.
func (h *passkeyHarness) register(a *softwareAuthenticator) *http.Cookie {
	h.t.Helper()
	mux := h.mux()

	begin := httptest.NewRequest(http.MethodPost, "/settings/security/passkeys/begin",
		strings.NewReader(`{"label":"Test key"}`))
	begin.Host = passkeyTestRPID
	begin = h.authed(begin)
	beginRec := httptest.NewRecorder()
	mux.ServeHTTP(beginRec, begin)
	if beginRec.Code != http.StatusOK {
		h.t.Fatalf("begin registration returned %d: %s", beginRec.Code, beginRec.Body.String())
	}
	var opts ceremonyOptions
	if err := json.Unmarshal(beginRec.Body.Bytes(), &opts); err != nil {
		h.t.Fatalf("decode creation options: %v", err)
	}
	if opts.PublicKey.Challenge == "" {
		h.t.Fatal("creation options carry no challenge")
	}
	cookie := sessionCookieFrom(h.t, beginRec)

	finish := httptest.NewRequest(http.MethodPost, "/settings/security/passkeys/finish",
		bytes.NewReader(a.registrationBody(h.t, opts.PublicKey.Challenge, passkeyTestOrigin, passkeyTestRPID)))
	finish.Host = passkeyTestRPID
	finish.Header.Set("Content-Type", "application/json")
	finish.AddCookie(cookie)
	finish = h.authed(finish)
	finishRec := httptest.NewRecorder()
	mux.ServeHTTP(finishRec, finish)
	if finishRec.Code != http.StatusOK {
		h.t.Fatalf("finish registration returned %d: %s", finishRec.Code, finishRec.Body.String())
	}
	// Finishing the ceremony rewrites the session (the challenge is consumed),
	// so the browser keeps the newest cookie.
	return sessionCookieFrom(h.t, finishRec)
}

type loginAttempt struct {
	code     int
	body     string
	redirect string
}

// beginLogin starts a discoverable login and returns the challenge plus the
// session cookie carrying it.
func (h *passkeyHarness) beginLogin() (string, *http.Cookie) {
	h.t.Helper()
	return h.beginLoginWithNext("")
}

func (h *passkeyHarness) beginLoginWithNext(next string) (string, *http.Cookie) {
	h.t.Helper()
	mux := h.mux()
	target := "/auth/passkey/begin"
	if next != "" {
		target += "?next=" + next
	}
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader("{}"))
	req.Host = passkeyTestRPID
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("begin login returned %d: %s", rec.Code, rec.Body.String())
	}
	var opts ceremonyOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &opts); err != nil {
		h.t.Fatalf("decode assertion options: %v", err)
	}
	return opts.PublicKey.Challenge, sessionCookieFrom(h.t, rec)
}

func (h *passkeyHarness) finishLogin(cookie *http.Cookie, body []byte) loginAttempt {
	h.t.Helper()
	mux := h.mux()
	req := httptest.NewRequest(http.MethodPost, "/auth/passkey/finish", bytes.NewReader(body))
	req.Host = passkeyTestRPID
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	attempt := loginAttempt{code: rec.Code, body: rec.Body.String()}
	var parsed map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	attempt.redirect = parsed["redirect"]
	return attempt
}

// ---- tests ------------------------------------------------------------------

// TestPasskeyRegisterAndSignIn is the whole happy path: register a passkey,
// then sign in with it and land on the same post-login route password login
// uses, honouring next.
func TestPasskeyRegisterAndSignIn(t *testing.T) {
	h := newPasskeyHarness(t)
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	var count int
	if err := db.Pool.QueryRow(h.ctx,
		`SELECT count(*) FROM _user_credential WHERE user_id = $1::uuid`, h.userID).Scan(&count); err != nil {
		t.Fatalf("count credentials: %v", err)
	}
	if count != 1 {
		t.Fatalf("stored credentials = %d, want 1", count)
	}

	// With the switch off, the ceremony refuses before any credential work.
	h.assertLoginRefusedWhileOff()

	h.enablePasskeyLogin()
	challenge, cookie := h.beginLogin()
	authenticator.signCount = 1
	attempt := h.finishLogin(cookie, authenticator.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, nil))
	if attempt.code != http.StatusOK {
		t.Fatalf("passkey login returned %d: %s", attempt.code, attempt.body)
	}
	if attempt.redirect == "" {
		t.Fatal("passkey login returned no redirect")
	}
	if !strings.HasPrefix(attempt.redirect, "/") {
		t.Fatalf("redirect %q is not a local path", attempt.redirect)
	}
	// The counter advanced in the database.
	var stored int64
	if err := db.Pool.QueryRow(h.ctx,
		`SELECT sign_count FROM _user_credential WHERE user_id = $1::uuid`, h.userID).Scan(&stored); err != nil {
		t.Fatalf("read sign count: %v", err)
	}
	if stored != 1 {
		t.Fatalf("stored sign count = %d, want 1", stored)
	}
}

func (h *passkeyHarness) assertLoginRefusedWhileOff() {
	h.t.Helper()
	mux := h.mux()
	req := httptest.NewRequest(http.MethodPost, "/auth/passkey/begin", strings.NewReader("{}"))
	req.Host = passkeyTestRPID
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		h.t.Fatalf("begin login with the switch off returned %d, want 403", rec.Code)
	}
}

// TestPasskeyChallengeIsSingleUse replays a verified assertion, with the
// authenticator reporting a static zero counter — the case where the counter
// guard cannot help. The second attempt must be refused because the challenge
// was already consumed and recorded against the credential.
func TestPasskeyChallengeIsSingleUse(t *testing.T) {
	h := newPasskeyHarness(t)
	h.enablePasskeyLogin()
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	// Counter stays 0 for both assertions on purpose: many platform
	// authenticators never increment, so replay detection must not depend on it.
	challenge, cookie := h.beginLogin()
	body := authenticator.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, nil)
	if attempt := h.finishLogin(cookie, body); attempt.code != http.StatusOK {
		t.Fatalf("first assertion returned %d: %s", attempt.code, attempt.body)
	}
	replay := h.finishLogin(cookie, body)
	if replay.code != http.StatusUnauthorized {
		t.Fatalf("replayed assertion returned %d, want 401 (%s)", replay.code, replay.body)
	}
	assertGenericPasskeyFailure(t, replay)
}

// TestPasskeyRejectsWrongOrigin: the collected client data names a different
// origin, so verification must fail even though the signature is valid.
func TestPasskeyRejectsWrongOrigin(t *testing.T) {
	h := newPasskeyHarness(t)
	h.enablePasskeyLogin()
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	challenge, cookie := h.beginLogin()
	authenticator.signCount = 1
	attempt := h.finishLogin(cookie, authenticator.assertionBody(t, challenge, "http://evil.example", passkeyTestRPID, nil))
	if attempt.code != http.StatusUnauthorized {
		t.Fatalf("wrong origin returned %d, want 401 (%s)", attempt.code, attempt.body)
	}
	assertGenericPasskeyFailure(t, attempt)
}

// TestPasskeyRejectsWrongRPID: the authenticator data is bound to another RP.
func TestPasskeyRejectsWrongRPID(t *testing.T) {
	h := newPasskeyHarness(t)
	h.enablePasskeyLogin()
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	challenge, cookie := h.beginLogin()
	authenticator.signCount = 1
	attempt := h.finishLogin(cookie, authenticator.assertionBody(t, challenge, passkeyTestOrigin, "other.example", nil))
	if attempt.code != http.StatusUnauthorized {
		t.Fatalf("wrong RP ID returned %d, want 401 (%s)", attempt.code, attempt.body)
	}
	assertGenericPasskeyFailure(t, attempt)
}

// TestPasskeyRejectsSignCountRegression: a counter that does not advance is a
// cloned authenticator, so the assertion is refused and logged.
func TestPasskeyRejectsSignCountRegression(t *testing.T) {
	h := newPasskeyHarness(t)
	h.enablePasskeyLogin()
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	authenticator.signCount = 5
	h.register(authenticator)

	challenge, cookie := h.beginLogin()
	authenticator.signCount = 3
	attempt := h.finishLogin(cookie, authenticator.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, nil))
	if attempt.code != http.StatusUnauthorized {
		t.Fatalf("counter regression returned %d, want 401 (%s)", attempt.code, attempt.body)
	}
	assertGenericPasskeyFailure(t, attempt)

	var logged int
	if err := db.Pool.QueryRow(h.ctx,
		`SELECT count(*) FROM _security_log WHERE event_type = 'passkey_clone_detected' AND user_id::text = $1`,
		h.userID).Scan(&logged); err != nil {
		t.Fatalf("read security log: %v", err)
	}
	if logged == 0 {
		t.Fatal("counter regression was refused but not logged as a clone signal")
	}
}

// TestPasskeyUnknownCredentialIsGeneric: an unknown credential id and a bad
// signature must be indistinguishable, or the endpoint enumerates users.
// TestPasskeyManagement covers the Settings -> Security operations: rename and
// delete, and the one refusal that matters — a passkey cannot be removed when it
// is the last way into an account.
func TestPasskeyManagement(t *testing.T) {
	h := newPasskeyHarness(t)
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	rows, err := db.ListUserCredentials(h.ctx, h.userID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("credentials = %d, %v; want 1", len(rows), err)
	}
	rowID := rows[0].ID

	post := func(path, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
		req.Host = passkeyTestRPID
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.mux().ServeHTTP(rec, h.authed(req))
		return rec
	}

	if rec := post("/settings/security/passkeys/rename", "credential_id="+rowID+"&label=Work+key"); rec.Code != http.StatusSeeOther {
		t.Fatalf("rename returned %d: %s", rec.Code, rec.Body.String())
	}
	if rows, _ = db.ListUserCredentials(h.ctx, h.userID); rows[0].Label != "Work key" {
		t.Fatalf("label after rename = %q", rows[0].Label)
	}

	// With a password set, removing the only passkey is allowed: it is not the
	// last way in.
	if rec := post("/settings/security/passkeys/delete", "credential_id="+rowID); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete returned %d: %s", rec.Code, rec.Body.String())
	}
	if rows, _ = db.ListUserCredentials(h.ctx, h.userID); len(rows) != 0 {
		t.Fatalf("credentials after delete = %d, want 0", len(rows))
	}

	// Without a password and without a linked provider it is the only way in,
	// so the same request is refused and the credential survives.
	if _, err := db.Pool.Exec(h.ctx, `UPDATE _user SET password_hash = '' WHERE _id::text = $1`, h.userID); err != nil {
		t.Fatalf("clear password: %v", err)
	}
	h.register(authenticator)
	rows, err = db.ListUserCredentials(h.ctx, h.userID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("credentials = %d, %v; want 1", len(rows), err)
	}
	rec := post("/settings/security/passkeys/delete", "credential_id="+rows[0].ID)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("delete returned %d: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=last_method") {
		t.Fatalf("redirect = %q, want the last-method refusal", loc)
	}
	if rows, _ = db.ListUserCredentials(h.ctx, h.userID); len(rows) != 1 {
		t.Fatalf("the last credential was removed anyway: %d remain", len(rows))
	}
}

func TestPasskeyUnknownCredentialIsGeneric(t *testing.T) {
	h := newPasskeyHarness(t)
	h.enablePasskeyLogin()
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	challenge, cookie := h.beginLogin()
	authenticator.signCount = 1

	unknown := newSoftwareAuthenticator(t)
	unknown.setUser(h.userID)
	unknownAttempt := h.finishLogin(cookie, unknown.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, nil))

	challenge, cookie = h.beginLogin()
	badSignature := newSoftwareAuthenticator(t)
	badSignature.setUser(h.userID)
	badSignature.credential = authenticator.credential // known id, wrong key
	badAttempt := h.finishLogin(cookie, badSignature.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, authenticator.credential))

	if unknownAttempt.code != http.StatusUnauthorized || badAttempt.code != http.StatusUnauthorized {
		t.Fatalf("statuses were %d and %d, want 401/401", unknownAttempt.code, badAttempt.code)
	}
	if unknownAttempt.body != badAttempt.body {
		t.Fatalf("responses differ: %q vs %q", unknownAttempt.body, badAttempt.body)
	}
	assertGenericPasskeyFailure(t, unknownAttempt)
}

// TestPasskeyLoginHonoursNext: the passkey path must land on the same
// post-login destination as password login, including a supplied next.
func TestPasskeyLoginHonoursNext(t *testing.T) {
	h := newPasskeyHarness(t)
	h.enablePasskeyLogin()
	authenticator := newSoftwareAuthenticator(t)
	authenticator.setUser(h.userID)
	h.register(authenticator)

	challenge, cookie := h.beginLoginWithNext("%2Fsettings%2Fsecurity")
	authenticator.signCount = 1
	attempt := h.finishLogin(cookie, authenticator.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, nil))
	if attempt.code != http.StatusOK {
		t.Fatalf("passkey login returned %d: %s", attempt.code, attempt.body)
	}
	if attempt.redirect != "/settings/security" {
		t.Fatalf("redirect = %q, want /settings/security", attempt.redirect)
	}

	// An absolute URL in next is dropped, exactly as sanitizeLoginNext does for
	// password login; an open redirect after sign-in is not acceptable on one
	// path and unacceptable on the other.
	challenge, cookie = h.beginLoginWithNext("https%3A%2F%2Fevil.example%2F")
	authenticator.signCount = 2
	attempt = h.finishLogin(cookie, authenticator.assertionBody(t, challenge, passkeyTestOrigin, passkeyTestRPID, nil))
	if attempt.code != http.StatusOK {
		t.Fatalf("passkey login returned %d: %s", attempt.code, attempt.body)
	}
	if strings.Contains(attempt.redirect, "evil.example") || !strings.HasPrefix(attempt.redirect, "/") {
		t.Fatalf("redirect = %q, want a local path", attempt.redirect)
	}
}

func assertGenericPasskeyFailure(t *testing.T, attempt loginAttempt) {
	t.Helper()
	var parsed map[string]string
	if err := json.Unmarshal([]byte(attempt.body), &parsed); err != nil {
		t.Fatalf("failure body is not JSON: %s", attempt.body)
	}
	if parsed["error"] != "passkey_failed" {
		t.Fatalf("failure code = %q, want passkey_failed", parsed["error"])
	}
}
