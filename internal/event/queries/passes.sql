-- name: CreatePass :one
-- CreatePass inserts a draft pass of a series and returns it. Postgres fills in id, status
-- (draft), version (1), created_at and updated_at. A name another pass of the series uses
-- (ignoring case) breaks passes_series_id_name_key, and an unknown series passes_series_id_fkey;
-- the caller recognizes each by name. The series isn't locked: the foreign key check locks it
-- FOR KEY SHARE, so it can't be deleted until the commit, like an event joining a series.
INSERT INTO passes (series_id, name, description, kind, seat_selection, currency, per_customer_limit, on_sale_at)
VALUES (@series_id, @name, @description, @kind, @seat_selection, @currency, @per_customer_limit, @on_sale_at)
RETURNING *;

-- name: GetPass :one
-- GetPass returns pgx.ErrNoRows if no pass has this id.
SELECT * FROM passes
WHERE id = @id;

-- name: GetPassForUpdate :one
-- GetPassForUpdate is GetPass that also locks the row until the transaction ends, like
-- GetVenueForUpdate. Use it in postgres.WithTx.
SELECT * FROM passes
WHERE id = @id
FOR UPDATE;

-- name: ListPasses :many
-- ListPasses returns the passes of a series, of every status, by name ignoring case and then id,
-- and an empty slice when there are none (or the series id is unknown: check the series to tell
-- them apart). There is no paging, since a series has only a few passes.
-- passes_series_id_name_key finds them in this order.
SELECT * FROM passes
WHERE series_id = @series_id
ORDER BY lower(name), id;

-- name: UpdatePass :one
-- UpdatePass replaces every changeable column of a pass and adds 1 to its version, if the pass
-- still has the version the change was based on (compare and set). Its series, kind and
-- seat_selection never change. pgx.ErrNoRows means no row matched: no pass has this id, or its
-- version is different. Run it after GetPassForUpdate in the same transaction, which tells those
-- cases apart. A name another pass of the series uses breaks passes_series_id_name_key.
UPDATE passes SET
    name = @name,
    description = @description,
    currency = @currency,
    per_customer_limit = @per_customer_limit,
    on_sale_at = @on_sale_at,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version
RETURNING *;

-- name: DeletePass :execrows
-- DeletePass deletes the pass if it still has the expected version and returns the number of
-- deleted rows: 0 means no pass has this id or its version is different. Its price options and
-- covered events go with it (ON DELETE CASCADE). Run it after GetPassForUpdate, which checks the
-- pass is a draft.
DELETE FROM passes
WHERE id = @id AND version = @version;
