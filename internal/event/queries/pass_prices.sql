-- name: CreatePassPrice :one
-- CreatePassPrice inserts a price option of a pass and returns it. Postgres fills in id, version
-- (1), created_at and updated_at. A name another option of the pass uses (ignoring case) breaks
-- pass_prices_pass_id_name_key; the caller recognizes it by name. Run it after GetPassForUpdate in
-- the same transaction, which checks the pass is a draft and keeps it so until the commit.
INSERT INTO pass_prices (pass_id, name, description, price_amount, visibility)
VALUES (@pass_id, @name, @description, @price_amount, @visibility)
RETURNING *;

-- name: GetPassPrice :one
-- GetPassPrice returns pgx.ErrNoRows if no price option has this id.
SELECT * FROM pass_prices
WHERE id = @id;

-- name: GetPassPriceForUpdate :one
-- GetPassPriceForUpdate is GetPassPrice that also locks the row until the transaction ends. Use it
-- in postgres.WithTx, after GetPassForUpdate (the parent before the child).
SELECT * FROM pass_prices
WHERE id = @id
FOR UPDATE;

-- name: ListPassPrices :many
-- ListPassPrices returns the price options of a pass in the order they were created, and an empty
-- slice when there are none (or the pass id is unknown: check the pass to tell them apart). There
-- is no paging, since a pass has only a few options. pass_prices_pass_id_name_key finds them;
-- sorting a few rows needs no index.
SELECT * FROM pass_prices
WHERE pass_id = @pass_id
ORDER BY created_at, id;

-- name: UpdatePassPrice :one
-- UpdatePassPrice replaces every changeable column of a price option and adds 1 to its version, if
-- the option still has the version the change was based on (compare and set). Its pass never
-- changes. pgx.ErrNoRows means no row matched: no option has this id, or its version is
-- different. Run it after GetPassPriceForUpdate in the same transaction, which tells those cases
-- apart. A name another option of the pass uses breaks pass_prices_pass_id_name_key.
UPDATE pass_prices SET
    name = @name,
    description = @description,
    price_amount = @price_amount,
    visibility = @visibility,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version
RETURNING *;

-- name: DeletePassPrice :execrows
-- DeletePassPrice deletes the price option if it still has the expected version and returns the
-- number of deleted rows: 0 means no option has this id or its version is different. Nothing
-- refers to it until bookings exist (M3).
DELETE FROM pass_prices
WHERE id = @id AND version = @version;

-- name: PassHasPrices :one
-- PassHasPrices reports whether the pass has a price option. Run it with the pass locked FOR
-- UPDATE: an option is only added with it locked. pass_prices_pass_id_name_key finds the rows.
SELECT EXISTS (SELECT 1 FROM pass_prices WHERE pass_id = @pass_id);
