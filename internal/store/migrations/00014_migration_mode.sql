-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  auth_schema text := CASE WHEN current_schema() = 'public' THEN 'auth' ELSE current_schema() || '_auth' END;
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  CREATE TABLE migration_mode (
    singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
    mode text NOT NULL CHECK(mode IN ('bridge','local')),
    issuer text NOT NULL, origin text NOT NULL, operator_subject text NOT NULL,
    changed_at timestamptz NOT NULL DEFAULT now()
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
  original_path text := current_setting('search_path');
BEGIN
  PERFORM set_config('search_path', format('%I,pg_catalog', auth_schema), true);

  IF EXISTS(SELECT FROM migration_mode) THEN
    RAISE EXCEPTION 'Cannot remove managed migration state';
  END IF;
  DROP TABLE migration_mode;
  PERFORM set_config('search_path', original_path, true);
END;
$$;
-- +goose StatementEnd
