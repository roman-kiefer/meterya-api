-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_accounts ADD COLUMN audit_ref uuid NOT NULL UNIQUE DEFAULT gen_random_uuid();
  CREATE TABLE security_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_ref uuid NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    kind text NOT NULL CHECK (kind IN (
      'account_created','account_migrated','password_changed','password_reset',
      'passkey_added','passkey_renamed','passkey_removed','session_revoked',
      'totp_changed','codes_generated','recovery_started','recovery_completed',
      'recovery_with_reset','login_succeeded'))
  );
  CREATE INDEX security_events_account ON security_events(account_ref, occurred_at);
  CREATE TABLE security_mail (
    event_id bigint PRIMARY KEY REFERENCES security_events(id),
    attempts integer NOT NULL DEFAULT 0,
    due_at timestamptz NOT NULL DEFAULT now()
  );
  CREATE INDEX security_mail_due ON security_mail(due_at);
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

  IF EXISTS(SELECT FROM security_events) THEN
    RAISE EXCEPTION 'Cannot remove a populated security journal';
  END IF;
  DROP TABLE security_mail;
  DROP TABLE security_events;
  ALTER TABLE pilot_accounts DROP COLUMN audit_ref;
PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
