-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_accounts ADD COLUMN first_name text, ADD COLUMN last_name text, ADD COLUMN locked_at timestamptz;
  ALTER TABLE pilot_sessions ADD COLUMN pending_email text, ADD COLUMN email_proof text, ADD COLUMN email_expiry timestamptz;
  ALTER TABLE security_events ADD COLUMN actor_ref uuid, DROP CONSTRAINT security_events_kind_check;
  ALTER TABLE security_events ADD CONSTRAINT security_events_kind_check CHECK (kind IN (
      'account_created','account_migrated','password_changed','password_reset',
      'passkey_added','passkey_renamed','passkey_removed','session_revoked',
      'totp_changed','codes_generated','recovery_started','recovery_completed',
      'recovery_with_reset','login_succeeded','profile_updated','email_changed','account_locked','account_unlocked'));
  ALTER TABLE account_attempts DROP CONSTRAINT IF EXISTS pilot_attempts_purpose_check;
  ALTER TABLE account_attempts DROP CONSTRAINT IF EXISTS account_attempts_purpose_check;
  ALTER TABLE account_attempts ADD CONSTRAINT account_attempts_purpose_check CHECK (purpose IN
    ('migration','enrollment','password','totp','registration','assertion','recovery_code','recovery_factor','recovery_codes','reset_mail','reset_password','email_send','email_verify'));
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

  IF EXISTS(SELECT FROM pilot_accounts WHERE locked_at IS NOT NULL OR first_name IS NOT NULL OR last_name IS NOT NULL) THEN
    RAISE EXCEPTION 'Cannot remove populated local profiles';
  END IF;
  ALTER TABLE security_events DROP CONSTRAINT security_events_kind_check, DROP COLUMN actor_ref;
  ALTER TABLE security_events ADD CONSTRAINT security_events_kind_check CHECK (kind IN (
      'account_created','account_migrated','password_changed','password_reset',
      'passkey_added','passkey_renamed','passkey_removed','session_revoked',
      'totp_changed','codes_generated','recovery_started','recovery_completed',
      'recovery_with_reset','login_succeeded'));
  ALTER TABLE pilot_sessions DROP COLUMN pending_email, DROP COLUMN email_proof, DROP COLUMN email_expiry;
  ALTER TABLE pilot_accounts DROP COLUMN first_name, DROP COLUMN last_name, DROP COLUMN locked_at;
  DELETE FROM account_attempts WHERE purpose IN ('email_send','email_verify');
  ALTER TABLE account_attempts DROP CONSTRAINT account_attempts_purpose_check;
  ALTER TABLE account_attempts ADD CONSTRAINT account_attempts_purpose_check CHECK (purpose IN
    ('migration','enrollment','password','totp','registration','assertion','recovery_code','recovery_factor','recovery_codes','reset_mail','reset_password'));
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
