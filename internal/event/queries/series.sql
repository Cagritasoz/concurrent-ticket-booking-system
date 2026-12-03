-- name: CreateSeries :one
-- CreateSeries inserts an event series and returns it. Postgres fills in id, version (1),
-- created_at and updated_at. It is in nothing (a series can span venues), so there is no parent to
-- lock, and names can repeat (the same play can have a run every year).
INSERT INTO event_series (name, description)
VALUES (@name, @description)
RETURNING *;

-- name: GetSeries :one
-- GetSeries returns pgx.ErrNoRows if no series has this id.
SELECT * FROM event_series
WHERE id = @id;

-- name: GetSeriesForUpdate :one
-- GetSeriesForUpdate is GetSeries that also locks the row until the transaction ends, like
-- GetVenueForUpdate. Use it in postgres.WithTx. An event joining the series meanwhile waits for
-- it: the foreign key check of events_series_id_fkey locks the series FOR KEY SHARE.
SELECT * FROM event_series
WHERE id = @id
FOR UPDATE;

-- name: ListSeries :many
-- ListSeries returns one page of the series, sorted by name ignoring case, with id deciding
-- between equal names. It is keyset pagination, like ListVenues: pass the name and id of the last
-- series of the previous page, or an empty name and the zero UUID for the first page. No index
-- serves it: there are far fewer series than events, and only admins list them.
SELECT * FROM event_series
WHERE (lower(name), id) > (lower(@after_name::text), @after_id::uuid)
ORDER BY lower(name), id
LIMIT @page_size;

-- name: UpdateSeries :one
-- UpdateSeries replaces every changeable column of a series and adds 1 to its version, if the
-- series still has the version the change was based on (compare and set). pgx.ErrNoRows means no
-- row matched: no series has this id, or its version is different. Run it after
-- GetSeriesForUpdate in the same transaction, which tells those cases apart.
UPDATE event_series SET
    name = @name,
    description = @description,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version
RETURNING *;

-- name: DeleteSeries :execrows
-- DeleteSeries deletes the series if it still has the expected version and returns the number of
-- deleted rows: 0 means no series has this id or its version is different. Only an empty series
-- can go: events in it break events_series_id_fkey, and passes passes_series_id_fkey (no ON
-- DELETE on either). Because Postgres decides, an event joining at the same moment can't slip in:
-- either it joins first and the delete is refused, or the delete wins and the join breaks the key.
DELETE FROM event_series
WHERE id = @id AND version = @version;
