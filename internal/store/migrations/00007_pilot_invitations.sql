-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_flows ADD COLUMN invitation_hash text NOT NULL DEFAULT ''
    CHECK (invitation_hash='' OR (purpose='enrollment' AND legacy_session_hash='' AND length(invitation_hash)=64));
  ALTER TABLE pilot_accounts ADD COLUMN invitation_verified_at timestamptz;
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

  IF EXISTS (SELECT 1 FROM pilot_accounts WHERE invitation_verified_at IS NOT NULL) THEN
    RAISE EXCEPTION 'Cannot remove local invitation support with registered accounts';
  END IF;
  DELETE FROM pilot_flows WHERE invitation_hash<>'';
  ALTER TABLE pilot_flows DROP COLUMN invitation_hash;
  ALTER TABLE pilot_accounts DROP COLUMN invitation_verified_at;
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
