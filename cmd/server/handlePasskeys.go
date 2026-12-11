package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"

	"velm/internal/auth"
	"velm/internal/db"
	"velm/internal/passkeys"
)

// Passkeys (issue #391): WebAuthn registration, sign-in, and management.
//
// Three rules run through this file.
//
//  1. A challenge is single use. The ceremony state lives in the signed session
//     cookie and is deleted before the assertion or attestation is verified, so
//     a replayed response finds nothing to verify against.
//  2. Failures are generic. An unknown credential id, a wrong origin, a bad
//     signature and a reused challenge all produce the same sentence to the
//     browser; only the security log records which it was. A message that
//     distinguishes them is a user-enumeration oracle.
//  3. Sign-in issues a session through the same code as password and federated
//     login (writeAuthenticatedSession), so passkey sign-in cannot drift out of
//     step with logout-everywhere.

const (
	passkeyCeremonyKey  = "passkey_ceremony"
	passkeyCeremonyReg  = "register"
	passkeyCeremonyAuth = "login"
	passkeyMaxBodyBytes = 64 << 10
)

// Status and error codes the settings page turns into sentences. The ceremony
// endpoints answer with one of these codes as JSON.
var passkeyStatusMessages = map[string]string{
	"passkey_added":   "Passkey added. You can now sign in with it.",
	"passkey_renamed": "Passkey renamed.",
	"passkey_removed": "Passkey removed.",
}

var passkeyErrorMessages = map[string]string{
	"passkey_failed":  "That passkey could not be added. Try again.",
	"passkey_exists":  "That authenticator is already registered to your account.",
	"passkey_missing": "That passkey was not found on your account.",
	"last_method":     "This is the only way to sign in to this account, so it cannot be removed.",
	"not_available":   "Passkeys are not configured on this instance.",
}

// The login ceremony's messages live in web/static/js/passkeys.js, not here:
// its endpoint answers JSON and the browser renders the sentence beside the
// button, so the codes above are the whole contract with the page.

// passkeyServiceOnce builds the relying party from the environment exactly once.
// It is separate from init so a misconfiguration does not stop the server: the
// feature reports itself unavailable and every other sign-in method works.
var (
	passkeyServiceOnce sync.Once
	passkeyServiceVal  *passkeys.Service
	passkeyServiceErr  error
)

func getPasskeyService() (*passkeys.Service, error) {
	passkeyServiceOnce.Do(func() {
		passkeyServiceVal, passkeyServiceErr = passkeys.New(passkeys.ConfigFromEnv())
		if passkeyServiceErr != nil {
			log.Printf("passkeys: unavailable: %v", passkeyServiceErr)
		}
	})
	return passkeyServiceVal, passkeyServiceErr
}

// passkeyCeremony is the state carried between begin and finish. The library's
// SessionData holds the challenge; the rest is what the finish handler needs to
// know which ceremony this is and where to send the person afterwards.
type passkeyCeremony struct {
	Kind    string `json:"kind"`
	UserID  string `json:"user_id,omitempty"`
	Label   string `json:"label,omitempty"`
	Next    string `json:"next,omitempty"`
	Session string `json:"session"`
}

func storePasskeyCeremony(w http.ResponseWriter, r *http.Request, c passkeyCeremony) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	session, _ := store.Get(r, "mysession")
	session.Values[passkeyCeremonyKey] = string(raw)
	return session.Save(r, w)
}

// takePasskeyCeremony reads and immediately deletes the ceremony. Deleting
// before verification is what makes the challenge single use: whatever happens
// next, this cookie can never be presented twice.
func takePasskeyCeremony(w http.ResponseWriter, r *http.Request) (passkeyCeremony, bool) {
	session, _ := store.Get(r, "mysession")
	raw, _ := session.Values[passkeyCeremonyKey].(string)
	if raw == "" {
		return passkeyCeremony{}, false
	}
	delete(session.Values, passkeyCeremonyKey)
	_ = session.Save(r, w)

	var c passkeyCeremony
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return passkeyCeremony{}, false
	}
	return c, true
}

// passkeyUser adapts a Velm account to the library's user interface.
type passkeyUser struct {
	id          string
	name        string
	credentials []webauthn.Credential
}

func (u *passkeyUser) WebAuthnID() []byte {
	// The user handle is the account id. It is stable and opaque, never an
	// email: an email changes and is not a safe thing to bake into an
	// authenticator's discoverable credential.
	return []byte(u.id)
}
func (u *passkeyUser) WebAuthnName() string        { return u.name }
func (u *passkeyUser) WebAuthnDisplayName() string { return u.name }
func (u *passkeyUser) WebAuthnCredentials() []webauthn.Credential {
	return u.credentials
}

func passkeyUserFor(ctx context.Context, userID, name string) (*passkeyUser, error) {
	rows, err := db.ListUserCredentials(ctx, userID)
	if err != nil {
		return nil, err
	}
	creds := make([]webauthn.Credential, 0, len(rows))
	for _, row := range rows {
		count, err := signCountToUint32(row.SignCount)
		if err != nil {
			return nil, err
		}
		creds = append(creds, passkeys.Credential(row.CredentialID, row.PublicKey,
			count, aaguidBytes(row.AAGUID), row.Transports))
	}
	return &passkeyUser{id: userID, name: name, credentials: creds}, nil
}

// signCountToUint32 narrows the BIGINT column back to the spec's unsigned
// 32-bit counter. A value outside that range is corruption, not a large
// counter, so it is refused rather than truncated into a plausible number —
// the counter is what detects a cloned authenticator, and a wrapped value would
// read as a regression on every use or as no regression at all.
func signCountToUint32(v int64) (uint32, error) {
	if v < 0 || v > math.MaxUint32 {
		return 0, fmt.Errorf("stored signature counter %d is outside the uint32 range", v)
	}
	return uint32(v), nil
}

func aaguidBytes(s string) []byte {
	clean := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	b, err := hex.DecodeString(clean)
	if err != nil {
		return nil
	}
	return b
}

func aaguidString(b []byte) string {
	if len(b) != 16 {
		return ""
	}
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func writePasskeyJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func passkeyError(w http.ResponseWriter, status int, code string) {
	writePasskeyJSON(w, status, map[string]string{"error": code})
}

// handlePasskeyRegisterBegin starts a registration ceremony for the signed-in
// user. The label is captured here because the finish request carries only the
// authenticator's response.
func handlePasskeyRegisterBegin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	svc, err := getPasskeyService()
	if err != nil {
		passkeyError(w, http.StatusServiceUnavailable, "not_available")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, passkeyMaxBodyBytes)
	var req struct {
		Label string `json:"label"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	label := strings.TrimSpace(req.Label)

	waUser, err := passkeyUserFor(ctx, userID, passkeyAccountName(r))
	if err != nil {
		http.Error(w, "Failed to load passkeys", http.StatusInternalServerError)
		return
	}
	creation, session, err := svc.BeginRegistration(waUser)
	if err != nil {
		log.Printf("passkeys: begin registration: %v", err)
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	encoded, err := passkeys.EncodeSession(session)
	if err != nil {
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	if err := storePasskeyCeremony(w, r, passkeyCeremony{
		Kind: passkeyCeremonyReg, UserID: userID, Label: label, Session: encoded,
	}); err != nil {
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	writePasskeyJSON(w, http.StatusOK, creation)
}

// handlePasskeyRegisterFinish verifies the attestation and stores the credential.
func handlePasskeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	svc, err := getPasskeyService()
	if err != nil {
		passkeyError(w, http.StatusServiceUnavailable, "not_available")
		return
	}

	ceremony, ok := takePasskeyCeremony(w, r)
	if !ok || ceremony.Kind != passkeyCeremonyReg || ceremony.UserID != userID {
		passkeyError(w, http.StatusBadRequest, "passkey_failed")
		return
	}
	session, err := passkeys.DecodeSession(ceremony.Session)
	if err != nil {
		passkeyError(w, http.StatusBadRequest, "passkey_failed")
		return
	}

	waUser, err := passkeyUserFor(ctx, userID, passkeyAccountName(r))
	if err != nil {
		http.Error(w, "Failed to load passkeys", http.StatusInternalServerError)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, passkeyMaxBodyBytes)
	credential, err := svc.FinishRegistration(waUser, session, r)
	if err != nil {
		_ = db.LogSecurityEvent(ctx, "passkey_registration_failed", "warn", userID,
			r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(), map[string]any{"reason": err.Error()})
		passkeyError(w, http.StatusBadRequest, "passkey_failed")
		return
	}

	label := strings.TrimSpace(ceremony.Label)
	if label == "" {
		label = defaultPasskeyLabel()
	}
	if len(label) > 80 {
		label = label[:80]
	}

	stored, err := db.CreateUserCredential(ctx, db.CreateUserCredentialInput{
		UserID:       userID,
		CredentialID: credential.ID,
		PublicKey:    credential.PublicKey,
		SignCount:    int64(credential.Authenticator.SignCount),
		Transports:   transportStrings(credential.Transport),
		AAGUID:       aaguidString(credential.Authenticator.AAGUID),
		Label:        label,
		BackedUp:     credential.Flags.BackupState,
	})
	if errors.Is(err, db.ErrCredentialAlreadyRegistered) {
		passkeyError(w, http.StatusConflict, "passkey_exists")
		return
	}
	if err != nil {
		log.Printf("passkeys: storing credential: %v", err)
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}

	_ = db.LogSecurityEvent(ctx, "passkey_registered", "info", userID,
		r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
		map[string]any{"credential_id": stored.ID, "label": stored.Label, "backed_up": stored.BackedUp})
	writePasskeyJSON(w, http.StatusOK, map[string]string{
		"status":   "passkey_added",
		"redirect": "/settings/security?status=passkey_added",
	})
}

// handlePasskeyLoginBegin starts a discoverable-credential ceremony, so the
// person signs in without typing an email first.
func handlePasskeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	settings, err := db.LoadAuthSettings(r.Context())
	if err != nil {
		http.Error(w, "Failed to load authentication settings", http.StatusInternalServerError)
		return
	}
	if !settings.PasskeyLoginEnabled {
		passkeyError(w, http.StatusForbidden, "passkey_off")
		return
	}
	svc, err := getPasskeyService()
	if err != nil {
		passkeyError(w, http.StatusServiceUnavailable, "not_available")
		return
	}

	assertion, session, err := svc.BeginLogin()
	if err != nil {
		log.Printf("passkeys: begin login: %v", err)
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	encoded, err := passkeys.EncodeSession(session)
	if err != nil {
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	if err := storePasskeyCeremony(w, r, passkeyCeremony{
		Kind:    passkeyCeremonyAuth,
		Next:    sanitizeLoginNext(r.URL.Query().Get("next")),
		Session: encoded,
	}); err != nil {
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	writePasskeyJSON(w, http.StatusOK, assertion)
}

// handlePasskeyLoginFinish verifies the assertion, applies the clone guard, and
// issues an ordinary authenticated session.
func handlePasskeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	settings, err := db.LoadAuthSettings(ctx)
	if err != nil {
		http.Error(w, "Failed to load authentication settings", http.StatusInternalServerError)
		return
	}
	if !settings.PasskeyLoginEnabled {
		passkeyError(w, http.StatusForbidden, "passkey_off")
		return
	}
	svc, err := getPasskeyService()
	if err != nil {
		passkeyError(w, http.StatusServiceUnavailable, "not_available")
		return
	}

	ceremony, ok := takePasskeyCeremony(w, r)
	if !ok || ceremony.Kind != passkeyCeremonyAuth {
		passkeyError(w, http.StatusBadRequest, "passkey_failed")
		return
	}
	session, err := passkeys.DecodeSession(ceremony.Session)
	if err != nil {
		passkeyError(w, http.StatusBadRequest, "passkey_failed")
		return
	}

	// The handler resolves the credential to its owner. Unknown credential ids
	// and mismatched user handles both fail here, before any signature work.
	var row *db.UserCredential
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		found, err := db.GetUserCredentialByCredentialID(ctx, rawID)
		if err != nil {
			return nil, err
		}
		if len(userHandle) > 0 && string(userHandle) != found.UserID {
			return nil, errors.New("credential user handle does not match its owner")
		}
		name := ""
		if u, err := loadUserByIDFromDB(found.UserID); err == nil {
			name = u.Name
		}
		u, err := passkeyUserFor(ctx, found.UserID, name)
		if err != nil {
			return nil, err
		}
		row = found
		return u, nil
	}

	r.Body = http.MaxBytesReader(w, r.Body, passkeyMaxBodyBytes)
	_, credential, err := svc.FinishLogin(handler, session, r)
	if err != nil || row == nil || credential == nil {
		// One log line with the real reason, one sentence to the browser.
		reason := "no matching credential"
		userID := ""
		if row != nil {
			userID = row.UserID
			reason = errText(err)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			_ = db.LogSecurityEvent(ctx, "passkey_login_failed", "warn", userID,
				r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(), map[string]any{"reason": reason})
		}
		passkeyError(w, http.StatusUnauthorized, "passkey_failed")
		return
	}

	// The challenge hash is what makes the ceremony single use server-side.
	// The cookie is deleted when the ceremony is read, but a client holding an
	// older cookie still presents an unchanged challenge, and an authenticator
	// that reports a static zero counter would otherwise authenticate twice.
	challengeHash := challengeDigest(session.Challenge)

	newCount := int64(credential.Authenticator.SignCount)
	// A counter that does not advance on a credential whose counter is not
	// zero is a clone signal: the same private key is in two authenticators.
	// Zero is exempt because many platform authenticators never increment.
	if row.SignCount > 0 && newCount <= row.SignCount {
		_ = db.LogSecurityEvent(ctx, "passkey_clone_detected", "critical", row.UserID,
			r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
			map[string]any{"credential_id": row.ID, "stored_sign_count": row.SignCount, "asserted_sign_count": newCount})
		passkeyError(w, http.StatusUnauthorized, "passkey_failed")
		return
	}
	updated, err := db.RecordCredentialAssertion(ctx, credential.ID, row.SignCount, newCount, credential.Flags.BackupState, challengeHash)
	if err != nil || !updated {
		// Lost the race, or the counter moved between read and write. Either
		// way this assertion cannot be attributed to a single use.
		_ = db.LogSecurityEvent(ctx, "passkey_clone_detected", "critical", row.UserID,
			r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
			map[string]any{"credential_id": row.ID, "stored_sign_count": row.SignCount, "asserted_sign_count": newCount})
		passkeyError(w, http.StatusUnauthorized, "passkey_failed")
		return
	}

	user, err := loadUserByIDFromDB(row.UserID)
	if err != nil {
		log.Printf("passkeys: loading user %s after assertion: %v", row.UserID, err)
		passkeyError(w, http.StatusInternalServerError, "passkey_failed")
		return
	}
	next := ceremony.Next
	if next == "" || next == "/" {
		next = defaultAuthenticatedRoute(ctx)
	}
	if err := writeAuthenticatedSession(w, r, user); err != nil {
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}
	_ = db.LogSecurityEvent(ctx, "passkey_login", "info", user.ID,
		r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(),
		map[string]any{"credential_id": row.ID})
	writePasskeyJSON(w, http.StatusOK, map[string]string{"redirect": next})
}

// handlePasskeyDelete removes one of the caller's passkeys.
func handlePasskeyDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	rowID := strings.TrimSpace(r.FormValue("credential_id"))
	if rowID == "" {
		http.Redirect(w, r, "/settings/security?error=passkey_missing", http.StatusSeeOther)
		return
	}

	// Removing the last way in locks the person out of their own account. The
	// set of ways in is password OR a linked provider OR a passkey; refuse only
	// when this passkey is the last of all of them.
	hasPassword, err := db.UserHasPassword(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load account state", http.StatusInternalServerError)
		return
	}
	identities, err := db.ListIdentitiesForUser(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load linked accounts", http.StatusInternalServerError)
		return
	}
	credentialCount, err := db.CountUserCredentials(ctx, userID)
	if err != nil {
		http.Error(w, "Failed to load passkeys", http.StatusInternalServerError)
		return
	}
	if !hasPassword && len(identities) == 0 && credentialCount <= 1 {
		http.Redirect(w, r, "/settings/security?error=last_method", http.StatusSeeOther)
		return
	}

	deleted, err := db.DeleteUserCredential(ctx, userID, rowID)
	if err != nil {
		http.Error(w, "Could not remove that passkey", http.StatusInternalServerError)
		return
	}
	if !deleted {
		http.Redirect(w, r, "/settings/security?error=passkey_missing", http.StatusSeeOther)
		return
	}
	_ = db.LogSecurityEvent(ctx, "passkey_removed", "info", userID,
		r.URL.Path, r.Method, r.RemoteAddr, r.UserAgent(), map[string]any{"credential_id": rowID})
	http.Redirect(w, r, "/settings/security?status=passkey_removed", http.StatusSeeOther)
}

// handlePasskeyRename relabels one of the caller's passkeys.
func handlePasskeyRename(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Invalid method", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	rowID := strings.TrimSpace(r.FormValue("credential_id"))
	label := strings.TrimSpace(r.FormValue("label"))
	if rowID == "" || label == "" {
		http.Redirect(w, r, "/settings/security?error=passkey_missing", http.StatusSeeOther)
		return
	}
	if len(label) > 80 {
		label = label[:80]
	}
	renamed, err := db.RenameUserCredential(ctx, userID, rowID, label)
	if err != nil {
		http.Error(w, "Could not rename that passkey", http.StatusInternalServerError)
		return
	}
	if !renamed {
		http.Redirect(w, r, "/settings/security?error=passkey_missing", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings/security?status=passkey_renamed", http.StatusSeeOther)
}

// challengeDigest identifies a ceremony's challenge across requests. The
// challenge itself is base64 text in the session state; hashing keeps the
// stored value a fixed size and means the row never holds a usable challenge.
func challengeDigest(challenge string) string {
	sum := sha256.Sum256([]byte(challenge))
	return hex.EncodeToString(sum[:])
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func transportStrings(in []protocol.AuthenticatorTransport) []string {
	out := make([]string, 0, len(in))
	for _, t := range in {
		out = append(out, string(t))
	}
	return out
}

func passkeyAccountName(r *http.Request) string {
	if name := strings.TrimSpace(auth.UserNameFromRequest(r)); name != "" {
		return name
	}
	return strings.TrimSpace(auth.UserEmailFromRequest(r))
}

// defaultPasskeyLabel names a credential the person did not label. A blank row
// is unmanageable on the settings page: two passkeys and no way to tell which
// is which is how someone deletes the wrong one.
func defaultPasskeyLabel() string {
	return "Passkey"
}
