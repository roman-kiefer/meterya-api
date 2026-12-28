-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_accounts ADD COLUMN emergency_required boolean,
    ADD COLUMN emergency_hash text, ADD COLUMN emergency_expires timestamptz;
  ALTER TABLE security_events DROP CONSTRAINT security_events_kind_check;
  ALTER TABLE security_events ADD CONSTRAINT security_events_kind_check CHECK (kind IN (
      'account_created','account_migrated','password_changed','password_reset',
      'passkey_added','passkey_renamed','passkey_removed','session_revoked',
      'totp_changed','codes_generated','recovery_started','recovery_completed',
      'recovery_with_reset','login_succeeded','profile_updated','email_changed','account_locked','account_unlocked','emergency_issued','key_rotated'));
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

  IF EXISTS(SELECT FROM pilot_accounts WHERE emergency_required) THEN
    RAISE EXCEPTION 'Cannot remove pending emergency recovery';
  END IF;
  ALTER TABLE pilot_accounts DROP COLUMN emergency_required, DROP COLUMN emergency_hash, DROP COLUMN emergency_expires;
  ALTER TABLE security_events DROP CONSTRAINT security_events_kind_check;
  ALTER TABLE security_events ADD CONSTRAINT security_events_kind_check CHECK (kind IN (
      'account_created','account_migrated','password_changed','password_reset',
      'passkey_added','passkey_renamed','passkey_removed','session_revoked',
      'totp_changed','codes_generated','recovery_started','recovery_completed',
      'recovery_with_reset','login_succeeded','profile_updated','email_changed','account_locked','account_unlocked'));
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
