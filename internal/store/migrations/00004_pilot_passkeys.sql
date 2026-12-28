-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_sessions ADD COLUMN authenticated_at timestamptz;
  UPDATE pilot_sessions SET authenticated_at = expires_at - interval '8 hours';
  ALTER TABLE pilot_sessions ALTER COLUMN authenticated_at SET NOT NULL;
  ALTER TABLE pilot_sessions ALTER COLUMN authenticated_at SET DEFAULT now();

  CREATE TABLE pilot_passkeys (
    credential_id bytea PRIMARY KEY,
    subject text NOT NULL REFERENCES pilot_accounts(subject),
    credential jsonb NOT NULL,
    revision bigint NOT NULL DEFAULT 1
  );
  CREATE INDEX pilot_passkeys_subject ON pilot_passkeys(subject);

  CREATE TABLE pilot_ceremonies (
    binding_hash text NOT NULL,
    purpose text NOT NULL CHECK(purpose IN ('registration', 'assertion')),
    subject text NOT NULL REFERENCES pilot_accounts(subject),
    ceremony jsonb NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY(binding_hash, purpose)
  );

  ALTER TABLE pilot_attempts DROP CONSTRAINT pilot_attempts_purpose_check;
  ALTER TABLE pilot_attempts ADD CONSTRAINT pilot_attempts_purpose_check
    CHECK(purpose IN ('migration', 'enrollment', 'password', 'totp', 'assertion', 'registration'));
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);
  IF EXISTS (SELECT 1 FROM pilot_passkeys) THEN
    RAISE EXCEPTION 'Cannot remove registered pilot passkeys';
  END IF;
  DROP TABLE pilot_ceremonies, pilot_passkeys;
  ALTER TABLE pilot_sessions DROP COLUMN authenticated_at;
  DELETE FROM pilot_attempts WHERE purpose IN ('assertion', 'registration');
  ALTER TABLE pilot_attempts DROP CONSTRAINT pilot_attempts_purpose_check;
  ALTER TABLE pilot_attempts ADD CONSTRAINT pilot_attempts_purpose_check
    CHECK(purpose IN ('migration', 'enrollment', 'password', 'totp'));
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
