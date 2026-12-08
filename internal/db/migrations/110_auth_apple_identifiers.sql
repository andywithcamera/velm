-- Apple's two public identifiers, given the same treatment as the client id.
--
-- Sign in with Apple has no client secret to paste. The "secret" is a JWT the
-- client signs with a P-256 key Apple issues once, and the token exchange is
-- authenticated by that signed assertion. Three values are therefore needed:
--
--   auth.provider.apple.client_id  the Services ID        (property, migration 108)
--   auth.provider.apple.team_id    the Apple Team ID      (property, here)
--   auth.provider.apple.key_id     the Key ID beside .p8  (property, here)
--   _auth_provider.client_secret_enc  the .p8 private key (encrypted column)
--
-- The split follows the rule set in 108: values that are merely identifiers
-- live in _property where an operator can see and edit them, and the one value
-- that is actually secret stays encrypted in _auth_provider. A Team ID or Key ID
-- leaking grants nothing — they are sent in the clear in the signed assertion's
-- claims and header — while the .p8 leaking grants the ability to mint client
-- secrets for the Services ID, which is why it does not live here.
--
-- Seeded empty so the keys are discoverable in System Properties (/t/_property)
-- rather than learned from source. Empty means not configured; enabling still
-- refuses without them.

DO $$
BEGIN
	IF to_regclass('_property') IS NULL THEN
		RAISE NOTICE 'Skipping Apple identifier seed: _property does not exist';
		RETURN;
	END IF;

	INSERT INTO _property (key, value)
	SELECT k, '' FROM (VALUES
		('auth.provider.apple.team_id'),
		('auth.provider.apple.key_id')
	) AS seeded(k)
	WHERE NOT EXISTS (SELECT 1 FROM _property p WHERE p.key = seeded.k);
END $$;
