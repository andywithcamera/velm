package db

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Identity storage tests. Gated on TEST_DATABASE_URL like the rest of the
// real-Postgres suite: a skip here means the environment is wrong.

func identityTestDB(t *testing.T) context.Context {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	previous := Pool
	Pool = pool
	t.Cleanup(func() {
		pool.Close()
		Pool = previous
	})
	if err := RunMigrations(ctx); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return ctx
}

func identityTestUser(t *testing.T, ctx context.Context, email string) string {
	t.Helper()
	var id string
	if err := Pool.QueryRow(ctx, `
		INSERT INTO _user (name, email, password_hash) VALUES ('Identity Test', $1, '')
		RETURNING _id::text`, email).Scan(&id); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = Pool.Exec(context.Background(), `DELETE FROM _user_identity WHERE user_id = $1`, id)
		_, _ = Pool.Exec(context.Background(), `DELETE FROM _user WHERE _id = $1`, id)
	})
	return id
}

func TestUserIdentityRoundTrip(t *testing.T) {
	ctx := identityTestDB(t)
	userID := identityTestUser(t, ctx, "identity-roundtrip@example.test")
	issuer := "https://idp.example.test/roundtrip"

	if _, err := FindIdentity(ctx, issuer, "subject-1"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("FindIdentity before linking = %v, want ErrIdentityNotFound", err)
	}

	created, err := CreateIdentity(ctx, userID, "test-provider", issuer, "subject-1", "Person@Example.test", true)
	if err != nil {
		t.Fatalf("CreateIdentity: %v", err)
	}
	if created.UserID != userID || created.Subject != "subject-1" {
		t.Fatalf("created identity read back wrong: %+v", created)
	}

	found, err := FindIdentity(ctx, issuer, "subject-1")
	if err != nil {
		t.Fatalf("FindIdentity: %v", err)
	}
	if found.ID != created.ID {
		t.Fatalf("FindIdentity returned %s, want %s", found.ID, created.ID)
	}

	// The same (issuer, subject) is the same identity, whoever tries to add it.
	if _, err := CreateIdentity(ctx, userID, "test-provider", issuer, "subject-1", "", false); !errors.Is(err, ErrIdentityAlreadyLinked) {
		t.Fatalf("duplicate CreateIdentity = %v, want ErrIdentityAlreadyLinked", err)
	}

	list, err := ListIdentitiesForUser(ctx, userID)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListIdentitiesForUser = %d rows, %v", len(list), err)
	}

	// A blank half of the key is not a lookup, it is a miss.
	if _, err := FindIdentity(ctx, issuer, "  "); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("FindIdentity with a blank subject = %v, want ErrIdentityNotFound", err)
	}

	if err := DeleteIdentity(ctx, userID, created.ID); err != nil {
		t.Fatalf("DeleteIdentity: %v", err)
	}
	if _, err := FindIdentity(ctx, issuer, "subject-1"); !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("identity survived deletion")
	}
}

func TestDeleteIdentityIsScopedToItsOwner(t *testing.T) {
	ctx := identityTestDB(t)
	owner := identityTestUser(t, ctx, "identity-owner@example.test")
	other := identityTestUser(t, ctx, "identity-other@example.test")
	issuer := "https://idp.example.test/scoped"

	created, err := CreateIdentity(ctx, owner, "test-provider", issuer, "subject-scoped", "", false)
	if err != nil {
		t.Fatalf("CreateIdentity: %v", err)
	}
	// Somebody else's user id must not remove it.
	if err := DeleteIdentity(ctx, other, created.ID); err != nil {
		t.Fatalf("DeleteIdentity: %v", err)
	}
	if _, err := FindIdentity(ctx, issuer, "subject-scoped"); err != nil {
		t.Fatal("an identity was deleted by a user who did not own it")
	}
}

func TestCreateFederatedUserRefusesADuplicateEmail(t *testing.T) {
	ctx := identityTestDB(t)
	identityTestUser(t, ctx, "federated-dup@example.test")

	if _, err := CreateFederatedUser(ctx, "federated-dup@example.test", "Dup", ""); !errors.Is(err, ErrEmailAlreadyRegistered) {
		t.Fatalf("CreateFederatedUser over an existing email = %v, want ErrEmailAlreadyRegistered", err)
	}

	created, err := CreateFederatedUser(ctx, "federated-new@example.test", "New", "")
	if err != nil {
		t.Fatalf("CreateFederatedUser: %v", err)
	}
	t.Cleanup(func() {
		_, _ = Pool.Exec(context.Background(), `DELETE FROM _user WHERE _id = $1`, created.ID)
	})
	has, err := UserHasPassword(ctx, created.ID)
	if err != nil {
		t.Fatalf("UserHasPassword: %v", err)
	}
	if has {
		t.Fatal("a federated account was created with a password")
	}
}
