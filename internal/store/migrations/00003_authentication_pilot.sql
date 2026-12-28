-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
EXECUTE format('CREATE SCHEMA %I', auth_schema);
PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

CREATE TABLE pilot_accounts (
  subject text PRIMARY KEY,
  email text NOT NULL UNIQUE,
  username text NOT NULL UNIQUE,
  password_salt bytea NOT NULL CHECK(octet_length(password_salt) = 16),
  password_hash bytea NOT NULL CHECK(octet_length(password_hash) = 32),
  password_version integer NOT NULL CHECK(password_version = 1),
  totp_secret bytea NOT NULL,
  last_totp_step bigint NOT NULL
);

CREATE TABLE pilot_flows (
  token_hash text PRIMARY KEY,
  purpose text NOT NULL CHECK(purpose IN ('migration', 'enrollment', 'login')),
  subject text NOT NULL,
  legacy_session_hash text NOT NULL DEFAULT '',
  email text NOT NULL DEFAULT '',
  username text NOT NULL DEFAULT '',
  csrf text NOT NULL DEFAULT '',
  nonce text NOT NULL DEFAULT '',
  verifier text NOT NULL DEFAULT '',
  totp_secret bytea,
  started_at timestamptz NOT NULL,
  expires_at timestamptz NOT NULL
);

CREATE TABLE pilot_sessions (
  token_hash text PRIMARY KEY,
  subject text NOT NULL REFERENCES pilot_accounts(subject),
  csrf text NOT NULL,
  expires_at timestamptz NOT NULL,
  last_seen timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE pilot_attempts (
  purpose text PRIMARY KEY CHECK(purpose IN ('migration', 'enrollment', 'password', 'totp')),
  window_start timestamptz NOT NULL,
  attempts integer NOT NULL
);
PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  has_accounts boolean;
BEGIN
  EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I.pilot_accounts)', auth_schema) INTO has_accounts;
  IF has_accounts THEN
    RAISE EXCEPTION 'Cannot remove auth schema with migrated accounts';
  END IF;
  EXECUTE format('DROP TABLE %1$I.pilot_attempts, %1$I.pilot_sessions, %1$I.pilot_flows, %1$I.pilot_accounts', auth_schema);
  EXECUTE format('DROP SCHEMA %I', auth_schema);
END;
$$;
-- +goose StatementEnd
