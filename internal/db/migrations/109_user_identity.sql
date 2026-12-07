-- Federated identities: the binding between a Velm account and one subject at
-- one external identity provider.
--
-- (issuer, subject) IS the identity, and it is unique. A provider's subject is
-- opaque and stable; everything else it sends (email, display name) may change
-- or be reassigned. Keying on email would let a recycled or reassigned address
-- at the provider walk into an existing Velm account, so email is stored for
-- display and never used to resolve a login.
--
-- issuer, not provider_slug, is the half of the key: the same provider may be
-- configured more than once (two Entra tenants) with different issuers, and a
-- slug is an administrative label an operator may rename.
--
-- subject/issuer carry a length floor: an empty subject from a malformed
-- id_token would otherwise create a row every future login matches.
--
-- No foreign key to _user. Velm's generic tables carry no FKs (see
-- MetadataGuards.go), so a deleted user leaving an orphan row is handled in
-- code by DeleteUserIdentities, not assumed away by the schema.

CREATE TABLE IF NOT EXISTS _user_identity (
	_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	_created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	user_id UUID NOT NULL,
	provider_slug TEXT NOT NULL,
	issuer TEXT NOT NULL,
	subject TEXT NOT NULL,
	email TEXT NOT NULL DEFAULT '',
	email_verified BOOLEAN NOT NULL DEFAULT FALSE,
	last_login_at TIMESTAMPTZ,
	CONSTRAINT uq_user_identity_subject UNIQUE (issuer, subject),
	CONSTRAINT chk_user_identity_subject CHECK (length(btrim(subject)) > 0 AND length(btrim(issuer)) > 0)
);

CREATE INDEX IF NOT EXISTS idx_user_identity_user ON _user_identity (user_id);
CREATE INDEX IF NOT EXISTS idx_user_identity_slug ON _user_identity (provider_slug);
