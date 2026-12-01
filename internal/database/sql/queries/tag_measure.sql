-- name: SnapshotNow :one
SELECT now()::timestamptz AS snapshot_at;

-- name: ListTagsForMeasure :many
SELECT id, name, promoted_at FROM tag ORDER BY id;

-- name: TagLivePairOverlaps :many
SELECT a.tag_id AS tag_a, b.tag_id AS tag_b, COUNT(*) AS document_count
FROM document_tag a
JOIN document_tag b ON b.document_id = a.document_id AND b.tag_id > a.tag_id
JOIN document d ON d.id = a.document_id
WHERE d.deleted_at IS NULL
GROUP BY a.tag_id, b.tag_id;

-- name: TagCompoundReconstructibility :many
WITH compound_parts AS (
    SELECT unnest(@compound_ids::bigint[]) AS compound_id,
           unnest(@part_ids::bigint[]) AS part_id
),
part_counts AS (
    SELECT compound_id, COUNT(DISTINCT part_id) AS part_count
    FROM compound_parts
    GROUP BY compound_id
),
carried AS (
    SELECT cp.compound_id, dt.document_id, COUNT(DISTINCT dt.tag_id) AS carried
    FROM compound_parts cp
    JOIN document_tag dt ON dt.tag_id = cp.part_id
    JOIN document d ON d.id = dt.document_id AND d.deleted_at IS NULL
    GROUP BY cp.compound_id, dt.document_id
)
SELECT carried.compound_id::bigint AS compound_id,
       COUNT(*) AS parts_intersection,
       COUNT(*) FILTER (WHERE dtc.document_id IS NOT NULL) AS both
FROM carried
JOIN part_counts pc ON pc.compound_id = carried.compound_id
LEFT JOIN document_tag dtc
       ON dtc.document_id = carried.document_id AND dtc.tag_id = carried.compound_id
WHERE carried.carried = pc.part_count
GROUP BY carried.compound_id;

-- name: InsertTagMeasurements :exec
INSERT INTO tag_measurement (run_id, snapshot_at, rule_set_version, operator, operands, numbers, state, caveats)
SELECT @run_id, @snapshot_at, @rule_set_version,
       r.operator, r.operands, r.numbers, r.state, r.caveats
FROM jsonb_to_recordset(@records::jsonb) AS r(
    operator text,
    operands text[],
    numbers jsonb,
    state text,
    caveats text[]
);

-- name: LatestTagWorklistRun :one
-- The latest run that produced measurement rows. A run of only coverage rows belongs to the completeness
-- audit, not a measurement sweep, so it never becomes the worklist run.
SELECT run_id, snapshot_at, rule_set_version
FROM tag_measurement r
WHERE EXISTS (
    SELECT 1 FROM tag_measurement x
    WHERE x.run_id = r.run_id AND x.operator <> 'coverage'
)
ORDER BY snapshot_at DESC, id DESC
LIMIT 1;

-- name: TagMeasurementRecordsForRun :many
-- All of a run's records, or one operator's rows when the operator is given, so a consumer that needs a
-- single worklist decodes only those records.
SELECT operator, operands, numbers, state, caveats
FROM tag_measurement
WHERE run_id = @run_id AND (sqlc.narg('operator')::text IS NULL OR operator = sqlc.narg('operator'))
ORDER BY id;

-- name: PruneTagMeasurements :execrows
-- Deletes every run outside the retention window: the newest @keep_runs runs by recency survive, and the
-- latest worklist run and latest coverage run survive unconditionally regardless of age. The worklist
-- predicate mirrors LatestTagWorklistRun and must change with it.
WITH runs AS (
    SELECT run_id, MAX(snapshot_at) AS last_snapshot, MAX(id) AS last_id
    FROM tag_measurement
    GROUP BY run_id
),
worklist_run AS (
    SELECT run_id FROM tag_measurement r
    WHERE EXISTS (
        SELECT 1 FROM tag_measurement x
        WHERE x.run_id = r.run_id AND x.operator <> 'coverage'
    )
    ORDER BY snapshot_at DESC, id DESC
    LIMIT 1
),
coverage_run AS (
    SELECT run_id FROM tag_measurement
    WHERE operator = 'coverage'
    ORDER BY snapshot_at DESC, id DESC
    LIMIT 1
),
victims AS (
    (SELECT run_id FROM runs
     ORDER BY last_snapshot DESC, last_id DESC
     OFFSET @keep_runs::int)
    EXCEPT
    SELECT run_id FROM worklist_run
    EXCEPT
    SELECT run_id FROM coverage_run
)
DELETE FROM tag_measurement
WHERE run_id IN (SELECT run_id FROM victims);
