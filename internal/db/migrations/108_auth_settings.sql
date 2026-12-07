-- Auth configuration: the instance-level switches that decide how people get
-- in, and the external identity providers they may use.
--
-- Why a table of its own rather than _property: _property is user data,
-- browsable and editable through the generic table UI. Whether self-signup is
-- open, and which tenant may assert an identity, are security decisions and
-- must have exactly one write path — the admin Authentication page.
--
-- _auth_setting is a key/value store with a JSONB value so adding a switch is
-- an insert, not a migration. Reads always go through the typed accessors in
-- AuthSettings.go, which apply a documented default when a key is absent: a
-- missing row must never mean "allow", and must never be a crash.
--
-- _auth_provider holds one row per external identity provider: the catalog
-- data (kind, issuer, scopes, order, enabled). The client secret is encrypted
-- with security.SecretCipher (the same cipher as _ai_connection.api_key_enc);
-- only a fingerprint is ever shown back. Rows are seeded disabled:
-- configuring a provider and enabling it are two separate acts, and an
-- instance upgraded into this schema must not suddenly offer sign-in through a
-- provider nobody has set up.
--
-- CLIENT IDS ARE NOT HERE. They live in _property under
-- auth.provider.<slug>.client_id, because the client id is a public identifier
-- the operator supplies, not a secret: it belongs with the other runtime
-- properties an operator can see and edit in System Properties (/t/_property),
-- and it needs no cipher. The client secret stays in this table: _property is
-- plain text, shows raw values in the generic table UI, and has no unique
-- constraint on key, so a secret parked there would be readable by anyone
-- holding admin on the table rather than by the code that has to use it.
-- Reads go through db.GetAuthProvider, which joins the two; nothing reads the
-- property directly, so the namespacing stays in one place.

CREATE TABLE IF NOT EXISTS _auth_setting (
	_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	_created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	key TEXT NOT NULL UNIQUE,
	value JSONB NOT NULL
);

INSERT INTO _auth_setting (key, value) VALUES
	('signup_enabled', 'false'::jsonb),
	('password_login_enabled', 'true'::jsonb),
	('passkey_login_enabled', 'false'::jsonb),
	('signup_allowed_domains', '[]'::jsonb),
	('signup_default_role', '""'::jsonb),
	('signup_require_email_verification', 'true'::jsonb)
ON CONFLICT (key) DO NOTHING;

CREATE TABLE IF NOT EXISTS _auth_provider (
	_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	_created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	slug TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL,
	display_name TEXT NOT NULL,
	issuer TEXT NOT NULL DEFAULT '',
	client_secret_enc TEXT NOT NULL DEFAULT '',
	scopes TEXT NOT NULL DEFAULT 'openid email profile',
	enabled BOOLEAN NOT NULL DEFAULT FALSE,
	sort_order INTEGER NOT NULL DEFAULT 100,
	CONSTRAINT chk_auth_provider_kind CHECK (kind IN ('oidc', 'apple')),
	-- A slug reaches the URL /auth/oidc/{slug}/start, so it is constrained
	-- here, not only in the handler: one bad row must not produce a route
	-- that string parsing later trips over.
	CONSTRAINT chk_auth_provider_slug CHECK (slug ~ '^[a-z0-9][a-z0-9-]{0,39}$')
);

CREATE INDEX IF NOT EXISTS idx_auth_provider_enabled ON _auth_provider (enabled, sort_order);

-- Seeded disabled. Google's issuer is stable; Microsoft's discovery document
-- reports a tenant-scoped issuer, so a single-tenant application puts its
-- tenant id in the issuer field.
INSERT INTO _auth_provider (slug, kind, display_name, issuer, scopes, enabled, sort_order) VALUES
	('google', 'oidc', 'Google', 'https://accounts.google.com', 'openid email profile', FALSE, 10),
	('microsoft', 'oidc', 'Microsoft', 'https://login.microsoftonline.com/common/v2.0', 'openid email profile', FALSE, 20),
	('apple', 'apple', 'Apple', 'https://appleid.apple.com', 'openid email name', FALSE, 30)
ON CONFLICT (slug) DO NOTHING;

-- One empty row per provider so the operator can find the keys where they
-- expect them, in System Properties, instead of learning the key format from
-- source. Empty means not configured; enabling still refuses without one.
-- One empty row per provider so the operator can find the keys where they
-- expect them, in System Properties, instead of learning the key format from
-- source. Empty means not configured; enabling still refuses without one.
--
-- _property is created from the system app's metadata (see 011, 022 and 044 for
-- the same guard), not by a migration, so it may not exist yet when this runs.
DO $$
BEGIN
	IF to_regclass('_property') IS NULL THEN
		RAISE NOTICE 'Skipping auth provider client id seed: _property does not exist';
		RETURN;
	END IF;

	INSERT INTO _property (key, value)
	SELECT k, '' FROM (VALUES
		('auth.provider.google.client_id'),
		('auth.provider.microsoft.client_id'),
		('auth.provider.apple.client_id')
	) AS seeded(k)
	WHERE NOT EXISTS (SELECT 1 FROM _property p WHERE p.key = seeded.k);
END $$;
