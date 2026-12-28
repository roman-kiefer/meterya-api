-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  CREATE TABLE pilot_recovery_codes (
    subject text NOT NULL REFERENCES pilot_accounts(subject),
    code_hash text NOT NULL CHECK(length(code_hash) = 64),
    PRIMARY KEY (subject, code_hash)
  );
  ALTER TABLE pilot_flows DROP CONSTRAINT pilot_flows_purpose_check;
  ALTER TABLE pilot_flows ADD CONSTRAINT pilot_flows_purpose_check
    CHECK(purpose IN ('migration', 'enrollment', 'login', 'recovery'));
  CREATE UNIQUE INDEX pilot_recovery_flow_subject ON pilot_flows(subject) WHERE purpose='recovery';
  ALTER TABLE pilot_attempts DROP CONSTRAINT pilot_attempts_purpose_check;
  ALTER TABLE pilot_attempts ADD CONSTRAINT pilot_attempts_purpose_check
    CHECK(purpose IN ('migration', 'enrollment', 'password', 'totp', 'assertion', 'registration',
      'recovery_code', 'recovery_factor', 'recovery_codes'));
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
  IF EXISTS (SELECT 1 FROM pilot_recovery_codes) OR EXISTS (SELECT 1 FROM pilot_flows WHERE purpose='recovery') THEN
    RAISE EXCEPTION 'Cannot remove issued pilot recovery codes or recovery flows';
  END IF;
  DROP TABLE pilot_recovery_codes;
  DROP INDEX pilot_recovery_flow_subject;
  ALTER TABLE pilot_flows DROP CONSTRAINT pilot_flows_purpose_check;
  ALTER TABLE pilot_flows ADD CONSTRAINT pilot_flows_purpose_check
    CHECK(purpose IN ('migration', 'enrollment', 'login'));
  DELETE FROM pilot_attempts WHERE purpose IN ('recovery_code', 'recovery_factor', 'recovery_codes');
  ALTER TABLE pilot_attempts DROP CONSTRAINT pilot_attempts_purpose_check;
  ALTER TABLE pilot_attempts ADD CONSTRAINT pilot_attempts_purpose_check
    CHECK(purpose IN ('migration', 'enrollment', 'password', 'totp', 'assertion', 'registration'));
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
