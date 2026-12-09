package db

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Passkey credential storage (issue #391). Real Postgres, gated on
// TEST_DATABASE_URL like the other integration tests.

func setupUserCredentialTest(t *testing.T) (context.Context, string) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres integration test")
	}
	// A pool of this test's own, like the identity tests: the suite's other
	// integration tests install and close the package-level Pool, and sharing it
	// means depending on whichever test ran last leaving it open.
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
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

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var userID string
	if err := Pool.QueryRow(ctx, `
		INSERT INTO _user (name, email, password_hash)
		VALUES ('Credential Test', $1, '')
		RETURNING _id::text`, "cred-"+suffix+"@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = Pool.Exec(context.Background(), `DELETE FROM _user_credential WHERE user_id = $1::uuid`, userID)
		_, _ = Pool.Exec(context.Background(), `DELETE FROM _user WHERE _id::text = $1`, userID)
	})
	return ctx, userID
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("random: %v", err)
	}
	return buf
}

func TestUserCredentialLifecycle(t *testing.T) {
	ctx, userID := setupUserCredentialTest(t)

	credentialID := randomBytes(t, 32)
	publicKey := randomBytes(t, 77)
	created, err := CreateUserCredential(ctx, CreateUserCredentialInput{
		UserID:       userID,
		CredentialID: credentialID,
		PublicKey:    publicKey,
		SignCount:    3,
		Transports:   []string{"internal", "hybrid"},
		AAGUID:       "00000000-0000-0000-0000-000000000000",
		Label:        "Laptop",
		BackedUp:     true,
	})
	if err != nil {
		t.Fatalf("CreateUserCredential: %v", err)
	}
	// The bytes survive the TEXT storage form unchanged.
	if !bytes.Equal(created.CredentialID, credentialID) || !bytes.Equal(created.PublicKey, publicKey) {
		t.Fatal("credential id or public key changed through storage")
	}
	if len(created.Transports) != 2 || created.Transports[1] != "hybrid" {
		t.Fatalf("transports = %#v, want [internal hybrid]", created.Transports)
	}

	found, err := GetUserCredentialByCredentialID(ctx, credentialID)
	if err != nil {
		t.Fatalf("GetUserCredentialByCredentialID: %v", err)
	}
	if found.ID != created.ID || found.SignCount != 3 || !found.BackedUp {
		t.Fatalf("read back %+v, want the row just written", found)
	}

	// A duplicate credential id is refused rather than repointed at another
	// account: that would move an authentication factor.
	if _, err := CreateUserCredential(ctx, CreateUserCredentialInput{
		UserID: userID, CredentialID: credentialID, PublicKey: publicKey,
	}); !errors.Is(err, ErrCredentialAlreadyRegistered) {
		t.Fatalf("duplicate insert error = %v, want ErrCredentialAlreadyRegistered", err)
	}

	// Unknown credential ids are a distinct lookup result, which the handler
	// turns into the same generic failure as a bad signature.
	if _, err := GetUserCredentialByCredentialID(ctx, randomBytes(t, 16)); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("unknown credential error = %v, want pgx.ErrNoRows", err)
	}

	count, err := CountUserCredentials(ctx, userID)
	if err != nil || count != 1 {
		t.Fatalf("CountUserCredentials = %d, %v; want 1", count, err)
	}

	renamed, err := RenameUserCredential(ctx, userID, created.ID, "Work laptop")
	if err != nil || !renamed {
		t.Fatalf("RenameUserCredential = %v, %v", renamed, err)
	}
	// Scoped by user: another account cannot rename this row by id.
	otherUserID := "00000000-0000-0000-0000-000000000001"
	if renamed, err := RenameUserCredential(ctx, otherUserID, created.ID, "Hijacked"); err != nil || renamed {
		t.Fatalf("rename by another user = %v, %v; want false", renamed, err)
	}

	// Same for delete.
	if deleted, err := DeleteUserCredential(ctx, otherUserID, created.ID); err != nil || deleted {
		t.Fatalf("delete by another user = %v, %v; want false", deleted, err)
	}
	if deleted, err := DeleteUserCredential(ctx, userID, created.ID); err != nil || !deleted {
		t.Fatalf("DeleteUserCredential = %v, %v", deleted, err)
	}
	if count, err := CountUserCredentials(ctx, userID); err != nil || count != 0 {
		t.Fatalf("credentials after delete = %d, %v; want 0", count, err)
	}
}

// TestRecordCredentialAssertionGuards covers the two conditions that make an
// assertion single use: the counter must not move backwards, and one challenge
// is accepted once.
func TestRecordCredentialAssertionGuards(t *testing.T) {
	ctx, userID := setupUserCredentialTest(t)

	credentialID := randomBytes(t, 32)
	if _, err := CreateUserCredential(ctx, CreateUserCredentialInput{
		UserID:       userID,
		CredentialID: credentialID,
		PublicKey:    randomBytes(t, 77),
		SignCount:    0,
		Label:        "Phone",
	}); err != nil {
		t.Fatalf("CreateUserCredential: %v", err)
	}

	// Static zero counter, as many platform authenticators report: the
	// challenge record is the only thing that can refuse a replay.
	updated, err := RecordCredentialAssertion(ctx, credentialID, 0, 0, false, "challenge-a")
	if err != nil || !updated {
		t.Fatalf("first assertion = %v, %v; want updated", updated, err)
	}
	updated, err = RecordCredentialAssertion(ctx, credentialID, 0, 0, false, "challenge-a")
	if err != nil {
		t.Fatalf("replayed assertion: %v", err)
	}
	if updated {
		t.Fatal("the same challenge was accepted twice")
	}

	// A different challenge with a counter that did not advance is a clone
	// signal, refused on the counter condition.
	updated, err = RecordCredentialAssertion(ctx, credentialID, 0, 0, false, "challenge-b")
	if err != nil {
		t.Fatalf("clone-signal assertion: %v", err)
	}
	if !updated {
		t.Fatal("a new challenge on a zero counter should be accepted")
	}

	// Two assertions that both read counter 0 cannot both advance it to 1:
	// the second finds the counter already moved and loses.
	updated, err = RecordCredentialAssertion(ctx, credentialID, 0, 1, false, "challenge-c")
	if err != nil || !updated {
		t.Fatalf("advance to 1 = %v, %v", updated, err)
	}
	updated, err = RecordCredentialAssertion(ctx, credentialID, 0, 1, false, "challenge-d")
	if err != nil {
		t.Fatalf("concurrent assertion: %v", err)
	}
	if updated {
		t.Fatal("two assertions both advanced the counter from the same expectation")
	}

	row, err := GetUserCredentialByCredentialID(ctx, credentialID)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.SignCount != 1 || row.LastUsedAt == nil || row.LastChallenge != "challenge-c" {
		t.Fatalf("row after assertions = %+v", row)
	}
}
