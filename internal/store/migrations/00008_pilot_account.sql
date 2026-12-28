-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  ALTER TABLE pilot_sessions
    ADD COLUMN public_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    ADD COLUMN replacement_totp bytea;
  ALTER TABLE pilot_passkeys
    ADD COLUMN public_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    ADD COLUMN label text NOT NULL DEFAULT '' CHECK (length(label)<=64);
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

  ALTER TABLE pilot_sessions DROP COLUMN public_id, DROP COLUMN replacement_totp;
  ALTER TABLE pilot_passkeys DROP COLUMN public_id, DROP COLUMN label;
PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
