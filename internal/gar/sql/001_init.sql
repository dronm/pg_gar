CREATE EXTENSION IF NOT EXISTS pg_trgm;

DO $gar$
DECLARE
	source_name text;
BEGIN
	IF getdatabaseencoding() <> 'UTF8' THEN
		RAISE EXCEPTION 'GAR requires a UTF8 PostgreSQL database';
	END IF;

	SELECT c.collname INTO source_name
	FROM pg_catalog.pg_collation AS c
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.collnamespace
	WHERE n.nspname = 'pg_catalog'
		AND c.collname IN ('pg_c_utf8', 'und-x-icu', 'C.utf8', 'C.UTF-8')
		AND c.collencoding IN (-1, pg_char_to_encoding('UTF8'))
	ORDER BY array_position(ARRAY['pg_c_utf8', 'und-x-icu', 'C.utf8', 'C.UTF-8'], c.collname::text)
	LIMIT 1;

	IF source_name IS NOT NULL THEN
		EXECUTE format('CREATE COLLATION gar.search_locale FROM pg_catalog.%I', source_name);
	ELSIF lower('Т') = 'т' THEN
		EXECUTE (
			SELECT format('CREATE COLLATION gar.search_locale (provider = libc, lc_collate = %L, lc_ctype = %L)',
				datcollate, datctype)
			FROM pg_catalog.pg_database WHERE datname = current_database()
		);
	ELSE
		RAISE EXCEPTION 'GAR requires a PostgreSQL collation with Unicode case folding';
	END IF;
END
$gar$;

CREATE TABLE gar.state (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	release bigint NOT NULL,
	regions text[] NOT NULL,
	applied_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE gar.import_log (
	id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	release bigint NOT NULL,
	mode text NOT NULL CHECK (mode IN ('full', 'delta')),
	regions text[] NOT NULL,
	imported_rows bigint NOT NULL,
	applied_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE gar.object_version (
	kind text NOT NULL CHECK (kind IN ('address', 'house')),
	region text NOT NULL,
	row_id bigint NOT NULL,
	object_id bigint NOT NULL,
	object_guid uuid NOT NULL,
	change_id bigint NOT NULL,
	prev_id bigint,
	next_id bigint,
	is_actual boolean NOT NULL,
	is_active boolean NOT NULL,
	name text NOT NULL,
	short_type text COLLATE gar.search_locale,
	level_id integer,
	house_type integer,
	add_type1 integer,
	add_num1 text,
	add_type2 integer,
	add_num2 text,
	PRIMARY KEY (kind, region, row_id)
);

CREATE INDEX object_version_current_idx
	ON gar.object_version (kind, object_id, change_id DESC, row_id DESC) WHERE is_actual;
CREATE INDEX object_version_predecessor_idx
	ON gar.object_version (kind, prev_id) WHERE prev_id IS NOT NULL;

CREATE TABLE gar.hierarchy_version (
	division text NOT NULL CHECK (division IN ('adm', 'mun')),
	region text NOT NULL,
	row_id bigint NOT NULL,
	object_id bigint NOT NULL,
	parent_id bigint,
	change_id bigint NOT NULL,
	prev_id bigint,
	next_id bigint,
	is_active boolean NOT NULL,
	PRIMARY KEY (division, region, row_id)
);

CREATE INDEX hierarchy_version_object_idx
	ON gar.hierarchy_version (division, object_id, change_id DESC, row_id DESC);

CREATE TABLE gar.dictionary (
	kind text NOT NULL,
	id integer NOT NULL,
	name text COLLATE gar.search_locale NOT NULL,
	short_name text COLLATE gar.search_locale,
	level_id integer,
	is_active boolean NOT NULL,
	PRIMARY KEY (kind, id)
);

CREATE TABLE gar.search_entry (
	division text NOT NULL,
	kind text NOT NULL,
	region text NOT NULL,
	object_id bigint NOT NULL,
	object_guid uuid NOT NULL,
	parent_id bigint,
	search_name text COLLATE gar.search_locale NOT NULL,
	addr_strucs jsonb NOT NULL,
	house_struc jsonb,
	PRIMARY KEY (division, kind, object_id)
);

DO $gar$
DECLARE
	extension_schema text;
BEGIN
	SELECT n.nspname INTO STRICT extension_schema
	FROM pg_catalog.pg_extension AS e
	JOIN pg_catalog.pg_namespace AS n ON n.oid = e.extnamespace
	WHERE e.extname = 'pg_trgm';

	EXECUTE format(
		'CREATE INDEX search_entry_name_idx ON gar.search_entry USING gin (search_name %I.gin_trgm_ops)',
		extension_schema
	);
END
$gar$;
CREATE INDEX search_entry_guid_idx ON gar.search_entry (object_guid, division);
CREATE INDEX search_entry_region_idx ON gar.search_entry (region, division, kind);

CREATE FUNCTION gar.format_name(name text, short_type text, level_id int, type_name text)
RETURNS text
LANGUAGE sql IMMUTABLE AS $$
	SELECT CASE
		WHEN short_type IN ('г', 'ул') THEN short_type || ' ' || name
		WHEN level_id = 1 THEN name
		ELSE concat_ws(' ', coalesce(nullif(lower(type_name COLLATE gar.search_locale), ''), nullif(short_type, '')), name)
	END
$$;

CREATE FUNCTION gar.format_house_part(name text, short_name text)
RETURNS text
LANGUAGE sql IMMUTABLE AS $$
	SELECT CASE
		WHEN lower(name COLLATE gar.search_locale) = 'корпус' OR rtrim(lower(short_name COLLATE gar.search_locale), '. ') IN ('к', 'корп') THEN 'к'
		WHEN lower(name COLLATE gar.search_locale) = 'строение' OR rtrim(lower(short_name COLLATE gar.search_locale), '. ') IN ('стр', 'с') THEN 'стр'
		ELSE coalesce(nullif(rtrim(lower(short_name COLLATE gar.search_locale), '. '), ''), lower(name COLLATE gar.search_locale))
	END
$$;

CREATE FUNCTION gar.find_address(
	pattern text,
	max_rows integer DEFAULT 10,
	region_code text DEFAULT NULL,
	hierarchy text DEFAULT 'adm'
)
RETURNS TABLE (
	object_id bigint, object_guid uuid, kind text, region text,
	search_name text, addr_strucs jsonb, house_struc jsonb
)
LANGUAGE sql STABLE AS $$
	SELECT s.object_id, s.object_guid, s.kind, s.region,
		s.search_name, s.addr_strucs, s.house_struc
	FROM gar.search_entry AS s
	WHERE s.division = hierarchy
		AND (region_code IS NULL OR s.region = region_code)
		AND s.search_name ILIKE pattern
	ORDER BY s.kind, char_length(s.search_name), s.search_name, s.object_id
	LIMIT greatest(max_rows, 0)
$$;

CREATE FUNCTION gar.address_by_guid(address_guid uuid, hierarchy text DEFAULT 'adm')
RETURNS TABLE (
	object_id bigint, object_guid uuid, kind text, region text,
	search_name text, addr_strucs jsonb, house_struc jsonb
)
LANGUAGE sql STABLE AS $$
	SELECT s.object_id, s.object_guid, s.kind, s.region,
		s.search_name, s.addr_strucs, s.house_struc
	FROM gar.search_entry AS s
	WHERE s.object_guid = address_guid AND s.division = hierarchy
	ORDER BY s.kind, s.object_id
$$;
