-- name: CreateTicketType :one
-- CreateTicketType inserts a ticket type of an event and returns it. Postgres fills in id,
-- version (1), created_at and updated_at. A name another type of the event uses (ignoring case)
-- breaks ticket_types_event_id_name_key, and an unknown event ticket_types_event_id_fkey; the
-- caller recognizes each by name. Run it after GetEventForUpdate in the same transaction, which
-- checks the event isn't announced and keeps it so until the commit.
INSERT INTO ticket_types (event_id, name, description, visibility)
VALUES (@event_id, @name, @description, @visibility)
RETURNING *;

-- name: GetTicketType :one
-- GetTicketType returns pgx.ErrNoRows if no ticket type has this id.
SELECT * FROM ticket_types
WHERE id = @id;

-- name: GetTicketTypeForUpdate :one
-- GetTicketTypeForUpdate is GetTicketType that also locks the row until the transaction ends,
-- like GetTierForUpdate. Use it in postgres.WithTx, after GetEventForUpdate (the parent before
-- the child).
SELECT * FROM ticket_types
WHERE id = @id
FOR UPDATE;

-- name: ListTicketTypes :many
-- ListTicketTypes returns the ticket types of an event in the order they were created, and an
-- empty slice when there are none (or the event id is unknown: check the event to tell them
-- apart). There is no paging, since an event has only a few types. ticket_types_event_id_name_key
-- finds them; sorting a few rows needs no index.
SELECT * FROM ticket_types
WHERE event_id = @event_id
ORDER BY created_at, id;

-- name: UpdateTicketType :one
-- UpdateTicketType replaces every changeable column of a ticket type and adds 1 to its version,
-- if the type still has the version the change was based on (compare and set). Its event never
-- changes. pgx.ErrNoRows means no row matched: no type has this id, or its version is different.
-- Run it after GetTicketTypeForUpdate in the same transaction, which tells those cases apart. A
-- name another type of the event uses breaks ticket_types_event_id_name_key.
UPDATE ticket_types SET
    name = @name,
    description = @description,
    visibility = @visibility,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version
RETURNING *;

-- name: DeleteTicketType :execrows
-- DeleteTicketType deletes the ticket type if it still has the expected version and returns the
-- number of deleted rows: 0 means no type has this id or its version is different. Its prices go
-- with it (ON DELETE CASCADE). Tickets have no type, so nothing else refers to it until bookings
-- exist (M3).
DELETE FROM ticket_types
WHERE id = @id AND version = @version;
