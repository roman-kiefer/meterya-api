-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_flows DROP CONSTRAINT pilot_flows_purpose_check;
  ALTER TABLE pilot_flows ADD CONSTRAINT pilot_flows_purpose_check
    CHECK(purpose IN ('migration','enrollment','login','recovery','reset_link','reset'));
  ALTER TABLE pilot_attempts DROP CONSTRAINT pilot_attempts_purpose_check;
  ALTER TABLE pilot_attempts ADD CONSTRAINT pilot_attempts_purpose_check
    CHECK(purpose IN ('migration','enrollment','password','totp','assertion','registration',
      'recovery_code','recovery_factor','recovery_codes','reset_mail','reset_password'));
  ALTER TABLE pilot_flows ADD COLUMN pending_salt bytea, ADD COLUMN pending_hash bytea,
    ADD CONSTRAINT pending_password CHECK (
      (purpose <> 'reset' AND pending_hash IS NULL AND pending_salt IS NULL) OR
      (purpose IN ('reset','recovery') AND pending_hash IS NOT NULL AND pending_salt IS NOT NULL
       AND octet_length(pending_hash)=32 AND octet_length(pending_salt)=16));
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

  DELETE FROM pilot_flows WHERE purpose IN ('reset_link','reset') OR pending_hash IS NOT NULL;
  DELETE FROM pilot_attempts WHERE purpose IN ('reset_mail','reset_password');
  ALTER TABLE pilot_flows DROP COLUMN pending_hash, DROP COLUMN pending_salt;
  ALTER TABLE pilot_flows DROP CONSTRAINT pilot_flows_purpose_check;
  ALTER TABLE pilot_flows ADD CONSTRAINT pilot_flows_purpose_check
    CHECK(purpose IN ('migration','enrollment','login','recovery'));
  ALTER TABLE pilot_attempts DROP CONSTRAINT pilot_attempts_purpose_check;
  ALTER TABLE pilot_attempts ADD CONSTRAINT pilot_attempts_purpose_check
    CHECK(purpose IN ('migration','enrollment','password','totp','assertion','registration',
      'recovery_code','recovery_factor','recovery_codes'));
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
