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
-- _auth_provider holds one row per external identity provider. The client
-- secret is encrypted with security.SecretCipher (the same cipher as
-- _ai_connection.api_key_enc); only a fingerprint is ever shown back. Rows are
-- seeded disabled: configuring a provider and enabling it are two separate
-- acts, and an instance that is upgraded into this schema must not suddenly
-- offer sign-in through a provider nobody has set up.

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
	client_id TEXT NOT NULL DEFAULT '',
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
