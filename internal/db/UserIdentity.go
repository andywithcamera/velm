package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrIdentityNotFound is returned by FindIdentity when the provider has never
// been linked to an account. Callers must distinguish "unlinked" (a signup or a
// refusal) from "the database said no", because they lead to opposite actions.
var ErrIdentityNotFound = errors.New("identity not found")

// UserIdentity is one binding between a Velm account and a subject at an
// external provider. Issuer and Subject together are the natural key; ProviderSlug
// is the label shown in Settings, and Email is informational only — it is never
// used to resolve a login (see 109_user_identity.sql).
type UserIdentity struct {
	ID            string
	UserID        string
	ProviderSlug  string
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	LastLoginAt   *time.Time
	CreatedAt     time.Time
}

const userIdentityColumns = `_id::text, user_id::text, provider_slug, issuer, subject,
	email, email_verified, last_login_at, _created_at`

// isUniqueViolation reports whether err is a Postgres unique-constraint failure.
// Named here rather than reused from a handler because the only meaning this
// package attaches to it is "someone else already holds this key".
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func scanUserIdentity(row pgx.Row) (*UserIdentity, error) {
	var u UserIdentity
	err := row.Scan(&u.ID, &u.UserID, &u.ProviderSlug, &u.Issuer, &u.Subject,
		&u.Email, &u.EmailVerified, &u.LastLoginAt, &u.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// FindIdentity resolves (issuer, subject) to its binding. It returns
// ErrIdentityNotFound rather than a nil,nil pair so a caller cannot accidentally
// treat a missing identity as an authenticated one.
func FindIdentity(ctx context.Context, issuer, subject string) (*UserIdentity, error) {
	issuer = strings.TrimSpace(issuer)
	subject = strings.TrimSpace(subject)
	if issuer == "" || subject == "" {
		// A blank half of the key can never match a row (the table's CHECK
		// forbids it), so answering "not found" is the honest result and
		// keeps a malformed id_token from turning into a 500.
		return nil, ErrIdentityNotFound
	}
	row := Pool.QueryRow(ctx, `SELECT `+userIdentityColumns+`
		FROM _user_identity WHERE issuer = $1 AND subject = $2 LIMIT 1`, issuer, subject)
	u, err := scanUserIdentity(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrIdentityNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find identity: %w", err)
	}
	return u, nil
}

// ListIdentitiesForUser returns every provider linked to one account, newest
// first, for the Settings → Security list.
func ListIdentitiesForUser(ctx context.Context, userID string) ([]UserIdentity, error) {
	rows, err := Pool.Query(ctx, `SELECT `+userIdentityColumns+`
		FROM _user_identity WHERE user_id = $1 ORDER BY _created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list identities: %w", err)
	}
	defer rows.Close()

	var out []UserIdentity
	for rows.Next() {
		u, err := scanUserIdentity(rows)
		if err != nil {
			return nil, fmt.Errorf("scan identity: %w", err)
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// ErrIdentityAlreadyLinked means the provider subject is bound to a different
// Velm account than the one being linked, which is a refusal and not a retry.
var ErrIdentityAlreadyLinked = errors.New("identity already linked to another account")

// CreateIdentity links a provider subject to an account. The UNIQUE constraint
// on (issuer, subject) is the real guard: two concurrent first-time logins with
// the same subject cannot both succeed, and the loser gets
// ErrIdentityAlreadyLinked rather than a duplicate row.
func CreateIdentity(ctx context.Context, userID, providerSlug, issuer, subject, email string, emailVerified bool) (*UserIdentity, error) {
	issuer = strings.TrimSpace(issuer)
	subject = strings.TrimSpace(subject)
	if issuer == "" || subject == "" {
		return nil, errors.New("identity issuer and subject are required")
	}
	row := Pool.QueryRow(ctx, `INSERT INTO _user_identity
		(user_id, provider_slug, issuer, subject, email, email_verified)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+userIdentityColumns,
		userID, providerSlug, issuer, subject, strings.TrimSpace(email), emailVerified)
	u, err := scanUserIdentity(row)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrIdentityAlreadyLinked
		}
		return nil, fmt.Errorf("create identity: %w", err)
	}
	return u, nil
}

// TouchIdentityLogin records a successful federated login. Failure here must not
// fail the login: the timestamp is bookkeeping.
func TouchIdentityLogin(ctx context.Context, identityID string) error {
	_, err := Pool.Exec(ctx, `UPDATE _user_identity
		SET last_login_at = NOW(), _updated_at = NOW() WHERE _id = $1`, identityID)
	return err
}

// RefreshIdentityProfile updates the cached email from the provider after a
// login, so Settings shows what the provider currently says. Email stays
// informational; a change here never re-resolves anybody's account.
func RefreshIdentityProfile(ctx context.Context, identityID, email string, emailVerified bool) error {
	_, err := Pool.Exec(ctx, `UPDATE _user_identity
		SET email = $2, email_verified = $3, _updated_at = NOW() WHERE _id = $1`,
		identityID, strings.TrimSpace(email), emailVerified)
	return err
}

// DeleteIdentity unlinks a provider from an account. Scoped by user_id so a
// signed-in user cannot unlink somebody else's identity by id.
func DeleteIdentity(ctx context.Context, userID, identityID string) error {
	_, err := Pool.Exec(ctx, `DELETE FROM _user_identity
		WHERE _id = $1 AND user_id = $2`, identityID, userID)
	return err
}

// DeleteUserIdentities removes every binding for an account. Called when a user
// is deleted: there is no foreign key to cascade (see 109_user_identity.sql).
func DeleteUserIdentities(ctx context.Context, userID string) error {
	_, err := Pool.Exec(ctx, `DELETE FROM _user_identity WHERE user_id = $1`, userID)
	return err
}
