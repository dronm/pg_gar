-- A delta can change the path of an object in another imported region.
-- Refresh the projection in the same transaction as the source rows.
CREATE TEMP TABLE next_search (
	LIKE gar.search_entry INCLUDING CONSTRAINTS
) ON COMMIT DROP;

ALTER TABLE next_search ADD PRIMARY KEY (division, kind, object_id);

CREATE TEMP TABLE current_object ON COMMIT DROP AS
SELECT o.*
FROM (
	SELECT DISTINCT ON (v.kind, v.object_id) v.*
	FROM gar.object_version AS v
	WHERE v.is_actual
	ORDER BY v.kind, v.object_id, v.change_id DESC, v.row_id DESC, v.region
) AS o
WHERE o.is_active AND o.next_id IS NULL AND NOT EXISTS (
	SELECT 1 FROM gar.object_version AS successor
	WHERE successor.kind = o.kind AND successor.prev_id = o.row_id
		AND successor.object_id = o.object_id
);

CREATE UNIQUE INDEX ON current_object (kind, object_id);
ANALYZE current_object;

CREATE TEMP TABLE current_hierarchy ON COMMIT DROP AS
SELECT h.division, h.object_id, h.parent_id
FROM (
	SELECT DISTINCT ON (v.division, v.object_id) v.*
	FROM gar.hierarchy_version AS v
	ORDER BY v.division, v.object_id, v.change_id DESC, v.is_active DESC, v.row_id DESC, v.region
) AS h
WHERE h.is_active AND h.next_id IS NULL;

CREATE UNIQUE INDEX ON current_hierarchy (division, object_id);
CREATE INDEX ON current_hierarchy (division, parent_id);
ANALYZE current_hierarchy;

CREATE TEMP TABLE address_component ON COMMIT DROP AS
SELECT
	o.object_id, o.object_guid, o.region, o.level_id,
	gar.format_name(o.name, short.name, o.level_id, t.name) AS label,
	jsonb_build_object(
		'aolevel', o.level_id,
		'aoguid', o.object_guid, 'shortname', short.name, 'offname', o.name, 'regioncode', o.region
	) AS component
FROM current_object AS o
CROSS JOIN LATERAL (SELECT rtrim(lower(o.short_type), '. ') AS name) AS short
LEFT JOIN LATERAL (
	SELECT d.name
	FROM gar.dictionary AS d
	WHERE d.kind = 'address' AND d.level_id = o.level_id
		AND rtrim(lower(d.short_name), '. ') = short.name
	ORDER BY d.is_active DESC, d.id
	LIMIT 1
) AS t ON true
WHERE o.kind = 'address';

CREATE UNIQUE INDEX ON address_component (object_id);
ANALYZE address_component;

WITH RECURSIVE address_path AS (
	SELECT div.name AS division, c.object_id, c.object_guid, c.region,
		h.parent_id, c.label AS search_name, jsonb_build_array(c.component) AS addr_strucs,
		ARRAY[c.object_id] AS visited
	FROM (VALUES ('adm'), ('mun')) AS div(name)
	CROSS JOIN address_component AS c
	LEFT JOIN current_hierarchy AS h ON h.division = div.name AND h.object_id = c.object_id
	WHERE c.level_id = 1 OR (h.object_id IS NOT NULL AND h.parent_id IS NULL)
	UNION ALL
	SELECT p.division, c.object_id, c.object_guid, c.region, h.parent_id,
		p.search_name || ', ' || c.label, p.addr_strucs || c.component, p.visited || c.object_id
	FROM address_path AS p
	JOIN current_hierarchy AS h ON h.division = p.division AND h.parent_id = p.object_id
	JOIN address_component AS c ON c.object_id = h.object_id
	WHERE c.level_id <> 1 AND NOT c.object_id = ANY(p.visited)
)
INSERT INTO next_search (division, kind, object_id, object_guid, region, parent_id, search_name, addr_strucs)
SELECT division, 'address', object_id, object_guid, region, parent_id, search_name, addr_strucs
FROM address_path;

ANALYZE next_search;

WITH RECURSIVE house_parent AS (
	SELECT h.division, h.object_id, h.parent_id, ARRAY[h.object_id, h.parent_id] AS visited
	FROM current_object AS o
	JOIN current_hierarchy AS h ON h.object_id = o.object_id
	WHERE o.kind = 'house' AND h.parent_id IS NOT NULL
	UNION ALL
	SELECT p.division, p.object_id, h.parent_id, p.visited || h.parent_id
	FROM house_parent AS p
	JOIN current_hierarchy AS h ON h.division = p.division AND h.object_id = p.parent_id
	WHERE NOT EXISTS (
		SELECT 1 FROM next_search AS s
		WHERE s.division = p.division AND s.kind = 'address' AND s.object_id = p.parent_id
	)
		AND h.parent_id IS NOT NULL AND NOT h.parent_id = ANY(p.visited)
		AND cardinality(p.visited) < 64
)
INSERT INTO next_search (
	division, kind, object_id, object_guid, region, parent_id, search_name, addr_strucs, house_struc
)
SELECT
	p.division, 'house', o.object_id, o.object_guid, o.region, p.parent_id,
	concat_ws(', ', s.search_name, nullif(concat_ws(' ',
		CASE WHEN o.name <> '' THEN concat_ws(' ',
			coalesce(nullif(rtrim(ht.short_name, '. '), ''), ht.name, 'д'), o.name) END,
		CASE WHEN o.add_num1 IS NOT NULL THEN concat_ws(' ', part.label1, o.add_num1) END,
		CASE WHEN o.add_num2 IS NOT NULL THEN concat_ws(' ', part.label2, o.add_num2) END
	), '')), s.addr_strucs,
	jsonb_build_object(
		'aoguid', s.object_guid, 'housenum', nullif(o.name, ''),
		'buildnum', house_parts.buildnum, 'strucnum', house_parts.strucnum,
		'houseguid', o.object_guid, 'house_type', o.house_type,
		'add_type1', o.add_type1, 'add_num1', o.add_num1, 'add_type2', o.add_type2, 'add_num2', o.add_num2
	)
FROM house_parent AS p
JOIN next_search AS s ON s.division = p.division AND s.kind = 'address' AND s.object_id = p.parent_id
JOIN current_object AS o ON o.kind = 'house' AND o.object_id = p.object_id
LEFT JOIN gar.dictionary AS ht ON ht.kind = 'house' AND ht.id = o.house_type
LEFT JOIN gar.dictionary AS t1 ON t1.kind = 'addhouse' AND t1.id = o.add_type1
LEFT JOIN gar.dictionary AS t2 ON t2.kind = 'addhouse' AND t2.id = o.add_type2
CROSS JOIN LATERAL (
	SELECT gar.format_house_part(t1.name, t1.short_name) AS label1,
		gar.format_house_part(t2.name, t2.short_name) AS label2
) AS part
CROSS JOIN LATERAL (
	SELECT
		coalesce(CASE WHEN part.label1 = 'к' THEN o.add_num1 END,
			CASE WHEN part.label2 = 'к' THEN o.add_num2 END) AS buildnum,
		coalesce(CASE WHEN part.label1 = 'стр' THEN o.add_num1 END,
			CASE WHEN part.label2 = 'стр' THEN o.add_num2 END) AS strucnum
) AS house_parts
WHERE o.name <> '' OR o.add_num1 IS NOT NULL OR o.add_num2 IS NOT NULL;

ANALYZE next_search;

DELETE FROM gar.search_entry AS current
WHERE NOT EXISTS (
	SELECT 1 FROM next_search AS candidate
	WHERE (candidate.division, candidate.kind, candidate.object_id) =
		(current.division, current.kind, current.object_id)
);

INSERT INTO gar.search_entry AS current
SELECT * FROM next_search
ON CONFLICT (division, kind, object_id) DO UPDATE SET
	region = EXCLUDED.region,
	object_guid = EXCLUDED.object_guid,
	parent_id = EXCLUDED.parent_id,
	search_name = EXCLUDED.search_name,
	addr_strucs = EXCLUDED.addr_strucs,
	house_struc = EXCLUDED.house_struc
WHERE (current.region, current.object_guid, current.parent_id,
		current.search_name, current.addr_strucs, current.house_struc)
	IS DISTINCT FROM
	(EXCLUDED.region, EXCLUDED.object_guid, EXCLUDED.parent_id,
		EXCLUDED.search_name, EXCLUDED.addr_strucs, EXCLUDED.house_struc);
