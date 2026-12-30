-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
BEGIN
  EXECUTE format('ALTER TABLE %I.pilot_accounts ALTER COLUMN totp_secret DROP NOT NULL', auth_schema);
  EXECUTE format('ALTER TABLE %I.pilot_flows ADD COLUMN migration_registration jsonb', auth_schema);
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
BEGIN
  EXECUTE format('ALTER TABLE %I.pilot_accounts ALTER COLUMN totp_secret SET NOT NULL', auth_schema);
  EXECUTE format('ALTER TABLE %I.pilot_flows DROP COLUMN migration_registration', auth_schema);
END $$;
-- +goose StatementEnd
