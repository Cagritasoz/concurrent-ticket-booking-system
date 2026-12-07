-- name: GetEventForShare :one
-- GetEventForShare is GetEvent that also locks the row FOR SHARE until the transaction ends: it
-- can't change (status, layout, series, currency) or be deleted, and its tiers can't change
-- either, since every tier change locks the event FOR UPDATE first. Other readers aren't blocked.
SELECT * FROM events
WHERE id = @id
FOR SHARE;

-- name: CreatePassEvent :one
-- CreatePassEvent adds an event to a pass, with the tier its ticket comes from, and returns the
-- row. series_id, currency and kind are the pass's and tier_sold_via the tier's: the composite
-- foreign keys compare them, so an event of another series or currency, or a tier of another
-- event or kind or sold only as single tickets, breaks pass_events_event_id_fkey or
-- pass_events_tier_id_fkey. An event the pass already covers breaks pass_events_pkey. Run it after
-- GetPassForUpdate and GetEventForShare in the same transaction.
INSERT INTO pass_events (pass_id, event_id, tier_id, series_id, currency, kind, tier_sold_via)
VALUES (@pass_id, @event_id, @tier_id, @series_id, @currency, @kind, @tier_sold_via)
RETURNING *;

-- name: GetPassEvent :one
-- GetPassEvent returns pgx.ErrNoRows if the pass doesn't cover the event.
SELECT * FROM pass_events
WHERE pass_id = @pass_id AND event_id = @event_id;

-- name: GetPassEventForUpdate :one
-- GetPassEventForUpdate is GetPassEvent that also locks the row until the transaction ends. Use it
-- in postgres.WithTx, after GetPassForUpdate (the parent before the child).
SELECT * FROM pass_events
WHERE pass_id = @pass_id AND event_id = @event_id
FOR UPDATE;

-- name: ListPassEvents :many
-- ListPassEvents returns the events a pass covers, by the event's start time, and an empty slice
-- when there are none (or the pass id is unknown: check the pass to tell them apart). The primary
-- key finds them; sorting a few rows needs no index.
SELECT pe.* FROM pass_events pe
JOIN events e ON e.id = pe.event_id
WHERE pe.pass_id = @pass_id
ORDER BY e.starts_at, e.id;

-- name: ListPassLayouts :many
-- ListPassLayouts returns the layouts of the events the pass covers, leaving out one event (the
-- one being added or changed), each once. A same_seat pass may have only one.
SELECT DISTINCT e.layout_id FROM pass_events pe
JOIN events e ON e.id = pe.event_id
WHERE pe.pass_id = @pass_id AND pe.event_id <> @except_event_id;

-- name: UpdatePassEventTier :one
-- UpdatePassEventTier changes the tier a covered event's ticket comes from and adds 1 to the
-- row's version, if it still has the version the change was based on (compare and set).
-- pgx.ErrNoRows means no row matched: the pass doesn't cover the event, or the version is
-- different. Run it after GetPassEventForUpdate in the same transaction, which tells those apart.
UPDATE pass_events SET
    tier_id = @tier_id,
    tier_sold_via = @tier_sold_via,
    version = version + 1,
    updated_at = now()
WHERE pass_id = @pass_id AND event_id = @event_id AND version = @version
RETURNING *;

-- name: DeletePassEvent :execrows
-- DeletePassEvent takes the event out of the pass if the row still has the expected version, and
-- returns the number of deleted rows: 0 means the pass doesn't cover the event or the version is
-- different.
DELETE FROM pass_events
WHERE pass_id = @pass_id AND event_id = @event_id AND version = @version;

-- name: EventInSameSeatPass :one
-- EventInSameSeatPass reports whether a same_seat pass covers the event: its events keep one
-- layout. Run it with the event locked FOR UPDATE: a pass only gains an event with it locked FOR
-- SHARE, so the answer holds until the commit.
SELECT EXISTS (
    SELECT 1 FROM pass_events pe
    JOIN passes p ON p.id = pe.pass_id
    WHERE pe.event_id = @event_id AND p.seat_selection = 'same_seat'
);

