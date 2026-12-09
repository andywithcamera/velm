package db

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// WebAuthn credentials (issue #391). One row per passkey a person registered.
//
// The row is the server's half of the credential record: the public key that
// verifies assertions, the signature counter that detects a cloned
// authenticator, and the display data the Settings -> Security page needs. The
// private key never leaves the authenticator, so nothing here is secret — but
// writing a row here creates an authentication factor, which is why the table
// is in protectedTableNames and adminOnlyTableNames.

// ErrCredentialAlreadyRegistered is returned when the same credential id is
// registered twice. That is either a duplicate submission or an authenticator
// that already has a row for this account, and either way the second write must
// not overwrite the first row's owner.
var ErrCredentialAlreadyRegistered = errors.New("credential is already registered")

type UserCredential struct {
	ID           string
	UserID       string
	CredentialID []byte
	PublicKey    []byte
	SignCount    int64
	Transports   []string
	AAGUID       string
	Label        string
	BackedUp     bool
	LastUsedAt   *time.Time
	// LastChallenge is the hash of the most recent challenge this credential
	// was accepted for; used to refuse a replayed ceremony.
	LastChallenge string
	CreatedAt     time.Time
}

type CreateUserCredentialInput struct {
	UserID       string
	CredentialID []byte
	PublicKey    []byte
	SignCount    int64
	Transports   []string
	AAGUID       string
	Label        string
	BackedUp     bool
}

// #nosec G101 -- a column list, not a credential
const userCredentialColumns = `
	_id::text, user_id::text, credential_id, public_key, sign_count, transports,
	aaguid, label, backed_up, last_used_at, last_challenge, _created_at
`

// The columns hold base64 TEXT (see migration 111), so encoding and decoding
// happen here and nowhere else: callers deal in the raw bytes the WebAuthn
// library speaks, and the storage form never leaks out of this file.
func encodeCredentialBytes(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

func decodeCredentialBytes(text string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, fmt.Errorf("decode stored credential bytes: %w", err)
	}
	return raw, nil
}

func scanUserCredential(row pgx.Row) (UserCredential, error) {
	var c UserCredential
	var credentialID, publicKey, transports string
	err := row.Scan(&c.ID, &c.UserID, &credentialID, &publicKey, &c.SignCount,
		&transports, &c.AAGUID, &c.Label, &c.BackedUp, &c.LastUsedAt, &c.LastChallenge, &c.CreatedAt)
	if err != nil {
		return c, err
	}
	if c.CredentialID, err = decodeCredentialBytes(credentialID); err != nil {
		return c, err
	}
	if c.PublicKey, err = decodeCredentialBytes(publicKey); err != nil {
		return c, err
	}
	c.Transports = splitTransports(transports)
	return c, nil
}

func splitTransports(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func joinTransports(transports []string) string {
	clean := make([]string, 0, len(transports))
	for _, t := range transports {
		if t = strings.TrimSpace(t); t != "" {
			clean = append(clean, t)
		}
	}
	return strings.Join(clean, ",")
}

// ListUserCredentials returns the caller's passkeys, oldest first, so the order
// on the settings page is stable across reloads.
func ListUserCredentials(ctx context.Context, userID string) ([]UserCredential, error) {
	if Pool == nil {
		return nil, fmt.Errorf("database pool is not initialized")
	}
	rows, err := Pool.Query(ctx, `SELECT `+userCredentialColumns+`
		FROM _user_credential WHERE user_id = $1::uuid ORDER BY _created_at ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []UserCredential
	for rows.Next() {
		c, err := scanUserCredential(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetUserCredentialByCredentialID resolves an assertion's credential id to its
// row. pgx.ErrNoRows means "unknown credential", which every caller must turn
// into the same generic failure: a distinct message for a known id versus an
// unknown one tells an attacker which credential ids exist.
func GetUserCredentialByCredentialID(ctx context.Context, credentialID []byte) (*UserCredential, error) {
	if Pool == nil {
		return nil, fmt.Errorf("database pool is not initialized")
	}
	c, err := scanUserCredential(Pool.QueryRow(ctx, `SELECT `+userCredentialColumns+`
		FROM _user_credential WHERE credential_id = $1`, encodeCredentialBytes(credentialID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, pgx.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func CountUserCredentials(ctx context.Context, userID string) (int, error) {
	if Pool == nil {
		return 0, fmt.Errorf("database pool is not initialized")
	}
	var n int
	err := Pool.QueryRow(ctx, `SELECT count(*) FROM _user_credential WHERE user_id = $1::uuid`, userID).Scan(&n)
	return n, err
}

// CreateUserCredential stores a freshly registered credential. A duplicate
// credential id is refused rather than replaced: overwriting would move an
// existing factor to whichever account registered it last.
func CreateUserCredential(ctx context.Context, in CreateUserCredentialInput) (UserCredential, error) {
	if Pool == nil {
		return UserCredential{}, fmt.Errorf("database pool is not initialized")
	}
	if len(in.CredentialID) == 0 || len(in.PublicKey) == 0 {
		return UserCredential{}, fmt.Errorf("credential id and public key are required")
	}
	if in.Transports == nil {
		in.Transports = []string{}
	}
	c, err := scanUserCredential(Pool.QueryRow(ctx, `
		INSERT INTO _user_credential
			(user_id, credential_id, public_key, sign_count, transports, aaguid, label, backed_up)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (credential_id) DO NOTHING
		RETURNING `+userCredentialColumns,
		in.UserID, encodeCredentialBytes(in.CredentialID), encodeCredentialBytes(in.PublicKey),
		in.SignCount, joinTransports(in.Transports), in.AAGUID, in.Label, in.BackedUp))
	if errors.Is(err, pgx.ErrNoRows) {
		return UserCredential{}, ErrCredentialAlreadyRegistered
	}
	return c, err
}

// RecordCredentialAssertion marks a challenge as consumed and advances the
// signature counter after a successful login.
//
// The WHERE clause is the guard, not an optimisation: it matches only if the
// stored counter is still the one the assertion was verified against AND this
// challenge has not already been accepted. So two assertions racing on one
// credential cannot both pass, an old session cookie cannot be replayed even
// when the authenticator reports a static zero counter, and no row updated
// means one of those happened — the caller refuses the login and logs it.
func RecordCredentialAssertion(ctx context.Context, credentialID []byte, expectedSignCount, newSignCount int64, backedUp bool, challengeHash string) (bool, error) {
	if Pool == nil {
		return false, fmt.Errorf("database pool is not initialized")
	}
	tag, err := Pool.Exec(ctx, `
		UPDATE _user_credential
		SET sign_count = $3, last_used_at = NOW(), backed_up = $4,
			last_challenge = $5, _updated_at = NOW()
		WHERE credential_id = $1 AND sign_count = $2 AND last_challenge IS DISTINCT FROM $5
	`, encodeCredentialBytes(credentialID), expectedSignCount, newSignCount, backedUp, challengeHash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// RenameUserCredential changes the label only, scoped by user so one account
// cannot rename another's key by guessing a row id.
func RenameUserCredential(ctx context.Context, userID, credentialRowID, label string) (bool, error) {
	if Pool == nil {
		return false, fmt.Errorf("database pool is not initialized")
	}
	tag, err := Pool.Exec(ctx, `
		UPDATE _user_credential SET label = $3, _updated_at = NOW()
		WHERE _id::text = $1 AND user_id = $2::uuid
	`, credentialRowID, userID, label)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DeleteUserCredential removes one of the caller's passkeys. Removing a
// credential is a hard delete: a soft-deleted credential would still verify an
// assertion unless every read remembered to filter it.
func DeleteUserCredential(ctx context.Context, userID, credentialRowID string) (bool, error) {
	if Pool == nil {
		return false, fmt.Errorf("database pool is not initialized")
	}
	tag, err := Pool.Exec(ctx, `DELETE FROM _user_credential WHERE _id::text = $1 AND user_id = $2::uuid`,
		credentialRowID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DeleteUserCredentials clears every passkey for an account. Called wherever a
// user is deleted, since the table carries no foreign key.
func DeleteUserCredentials(ctx context.Context, userID string) error {
	if Pool == nil {
		return fmt.Errorf("database pool is not initialized")
	}
	_, err := Pool.Exec(ctx, `DELETE FROM _user_credential WHERE user_id = $1::uuid`, userID)
	return err
}
