-- Passkeys: one row per WebAuthn credential a person has registered.
--
-- "Passcode" in the auth brief (issue #391) means a passkey — Touch ID, Face
-- ID, Windows Hello, a security key — not a device PIN and not an emailed code.
-- The row is the credential record the WebAuthn spec describes: an opaque
-- credential id, the public key that verifies assertions signed by the private
-- key that never leaves the authenticator, a signature counter, and enough
-- display data (label, transports, aaguid) to let a person tell their keys
-- apart on Settings -> Security.
--
-- WHY TEXT AND NOT BYTEA. credential_id and public_key are byte strings in the
-- spec, but every table in this database is also read by the app-definition
-- layer (PhysicalMetadata.go -> validateBuilderColumnDataType), which supports
-- a fixed set of column types and refuses the rest, bytea included. A bytea
-- column here would not fail this migration; it would fail the next boot, in a
-- parser that has nothing to do with passkeys. So they are stored as base64
-- TEXT: lossless, comparable, indexable, and encodable in exactly one place
-- (internal/db/UserCredential.go) so no caller handles the text form.
--
-- transports is the authenticator's transport hints, comma separated for the
-- same reason: TEXT[] is not in the supported set either.
--
-- credential_id is the lookup key and is unique: an authenticator generates it,
-- the server never does, and a duplicate would make "which user owns this
-- credential" ambiguous at exactly the moment authentication depends on it.
--
-- last_challenge holds the hash of the most recent assertion challenge this
-- credential was accepted for. The session cookie is single use from the
-- browser's point of view only: an attacker replaying an old cookie presents an
-- unchanged ceremony, so without a server-side record the challenge would still
-- verify. Platform authenticators that never increment their counter make that
-- the only guard there is, which is why it lives on the credential row and is
-- part of the same conditional UPDATE as the counter.
--
-- sign_count is BIGINT, not INTEGER: the spec allows any unsigned 32-bit value
-- and the storage should not be the thing that wraps. A counter that goes
-- backwards is a clone signal (see db.RecordCredentialAssertion), not a value
-- to clamp.
--
-- aaguid is TEXT rather than UUID: the all-zero AAGUID (no attestation, most
-- platform authenticators) is a valid value, and an empty string must not fail
-- an insert because it is not parseable as a UUID.
--
-- No foreign key to _user, for the same reason as _user_identity: Velm's
-- generic tables carry none (see MetadataGuards.go), so a deleted user's
-- orphan row is cleaned up in code by DeleteUserCredentials.
--
-- The table is protected and admin-only (MetadataGuards.go): a credential row
-- must never be readable or writable through the generic table editor, because
-- writing one is writing an authentication factor.

CREATE TABLE IF NOT EXISTS _user_credential (
	_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	_created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	user_id UUID NOT NULL,
	credential_id TEXT NOT NULL,
	public_key TEXT NOT NULL,
	sign_count BIGINT NOT NULL DEFAULT 0,
	transports TEXT NOT NULL DEFAULT '',
	aaguid TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	backed_up BOOLEAN NOT NULL DEFAULT FALSE,
	last_used_at TIMESTAMPTZ,
	last_challenge TEXT NOT NULL DEFAULT '',
	CONSTRAINT uq_user_credential_id UNIQUE (credential_id),
	CONSTRAINT chk_user_credential_id CHECK (length(credential_id) > 0),
	CONSTRAINT chk_user_credential_public_key CHECK (length(public_key) > 0)
);

CREATE INDEX IF NOT EXISTS idx_user_credential_user ON _user_credential (user_id);
