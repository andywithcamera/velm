package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrEmailAlreadyRegistered means a local account already exists for the
// address a provider just asserted. It is a refusal, not a merge: Velm does not
// link a federated identity to an existing account on the strength of an email
// address (see the identity-linking rules on the login handler). Permission to
// link must be given while signed in.
var ErrEmailAlreadyRegistered = errors.New("email already registered")

// FederatedUser is the account created for a first-time external sign-in.
type FederatedUser struct {
	ID    string
	Email string
	Name  string
}

// CreateFederatedUser creates a user with no password hash and, when
// defaultRole names a role, puts it in the group that carries that role.
//
// An account with no password and no identity row would be unusable — the caller
// creates the identity in the same transaction — so this function is only called
// from the signup path, never from an admin "new user" flow.
//
// _user has no unique constraint on email (lookups use LIMIT 1), so the
// collision check is explicit here rather than left to the database.
func CreateFederatedUser(ctx context.Context, email, name, defaultRole string) (*FederatedUser, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	name = strings.TrimSpace(name)
	if email == "" {
		return nil, errors.New("cannot create a user without an email")
	}
	if name == "" {
		name = email
	}

	tx, err := Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existing string
	err = tx.QueryRow(ctx, `SELECT _id::text FROM _user WHERE lower(email) = $1 LIMIT 1`, email).Scan(&existing)
	if err == nil {
		return nil, ErrEmailAlreadyRegistered
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("check existing user: %w", err)
	}

	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO _user (name, email, password_hash)
		VALUES ($1, $2, '')
		RETURNING _id::text`, name, email).Scan(&id); err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}

	if role := strings.TrimSpace(defaultRole); role != "" {
		// Roles are granted through groups (#199). If no group carries the
		// configured role, the account is created with no permissions: that is
		// the safe outcome, and the admin sees it plainly in the member list.
		if _, err := tx.Exec(ctx, `
			INSERT INTO _group_membership (group_id, user_id)
			SELECT gr.group_id, $2
			FROM _group_role gr
			JOIN _role r ON r._id = gr.role_id
			WHERE lower(r.name) = lower($1)
			ON CONFLICT (group_id, user_id) DO NOTHING`, role, id); err != nil {
			return nil, fmt.Errorf("grant default role: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	InvalidateAuthzCache()
	return &FederatedUser{ID: id, Email: email, Name: name}, nil
}

// UserExistsByEmail reports whether any account holds this address. Used before
// a federated signup so the refusal names the real reason.
func UserExistsByEmail(ctx context.Context, email string) (bool, error) {
	var exists bool
	err := Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM _user WHERE lower(email) = $1)`,
		strings.TrimSpace(strings.ToLower(email))).Scan(&exists)
	return exists, err
}

// UserHasPassword reports whether an account can sign in with a password.
// Federated accounts are created with an empty hash, so this is what tells the
// security page whether removing an identity would lock the user out.
func UserHasPassword(ctx context.Context, userID string) (bool, error) {
	var has bool
	err := Pool.QueryRow(ctx, `SELECT COALESCE(password_hash, '') <> '' FROM _user WHERE _id::text = $1 LIMIT 1`,
		userID).Scan(&has)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return has, err
}
