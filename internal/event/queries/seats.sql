-- name: CreateSeats :many
-- CreateSeats inserts many seats of one section in one statement and returns them; Postgres
-- fills in id, physical_seat_key (a new one per seat), version (1), created_at and updated_at.
-- The seats come as one array per column, all of the same length: seat i is the i-th element of
-- each. Several unnest calls in one select list run in step (since Postgres 10), so the subquery
-- turns the arrays into rows, like zipping them; the caller keeps the lengths equal (a shorter
-- array would be padded with NULLs, which the NOT NULL columns refuse). One statement, not one
-- per seat, so 1,000 seats are one round trip, and either all of them are stored or none. (One
-- unnest of several arrays would say the same, but sqlc's analyzer doesn't know that form.)
--
-- view_notes uses '' for "no note" (NULL), since a Go []string can't hold NULLs. An unknown
-- section, or a standing one, breaks seats_section_id_fkey (seats reference the section with
-- its kind, always 'seated'); a seat at a position or with labels another seat of the section
-- already has (also one earlier in the same arrays) breaks seats_section_id_position_key or
-- seats_section_id_label_key. Run it after locking the venue, the hall and the layout (FOR SHARE,
-- which check the layout is a draft) and the section (FOR SHARE).
INSERT INTO seats (section_id, row_label, seat_label, row_position, seat_position,
                   type, restricted_view, view_note, aisle)
SELECT @section_id::uuid, s.row_label, s.seat_label, s.row_position, s.seat_position,
       s.type, s.restricted_view, NULLIF(s.view_note, ''), s.aisle
FROM (
    SELECT unnest(@row_labels::text[])          AS row_label,
           unnest(@seat_labels::text[])         AS seat_label,
           unnest(@row_positions::integer[])    AS row_position,
           unnest(@seat_positions::integer[])   AS seat_position,
           unnest(@types::text[])               AS type,
           unnest(@restricted_views::boolean[]) AS restricted_view,
           unnest(@view_notes::text[])          AS view_note,
           unnest(@aisles::boolean[])           AS aisle
) AS s
RETURNING *;

-- name: GetSeat :one
-- GetSeat returns pgx.ErrNoRows if no seat has this id.
SELECT * FROM seats
WHERE id = @id;

-- name: GetSeatForUpdate :one
-- GetSeatForUpdate is GetSeat that also locks the row until the transaction ends, like
-- GetSectionForUpdate. Use it in postgres.WithTx, after locking the venue, the hall, the layout
-- and the section.
SELECT * FROM seats
WHERE id = @id
FOR UPDATE;

-- name: ListSeats :many
-- ListSeats returns every seat of a section, row by row and seat by seat as seen from the stage,
-- and an empty slice when there are none (or the section id is unknown: check the section to
-- tell them apart). Positions are unique per section, so the order is the same on every call;
-- seats_section_id_position_key returns them already in this order. No paging: a seat map needs
-- all of a section's seats at once, and a section has at most a few thousand.
SELECT * FROM seats
WHERE section_id = @section_id
ORDER BY row_position, seat_position;

-- name: UpdateSeat :one
-- UpdateSeat replaces every changeable column of a seat and adds 1 to its version, if the seat
-- still has the version the change was based on (compare and set). A seat stays in its section,
-- and its physical_seat_key never changes. pgx.ErrNoRows means no row matched: no seat has this
-- id, or its version is different. Run it after GetSeatForUpdate in the same transaction. A
-- position or labels another seat of the section has break seats_section_id_position_key or
-- seats_section_id_label_key.
UPDATE seats SET
    row_label = @row_label,
    seat_label = @seat_label,
    row_position = @row_position,
    seat_position = @seat_position,
    type = @type,
    restricted_view = @restricted_view,
    view_note = @view_note,
    aisle = @aisle,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version
RETURNING *;

-- name: DeleteSeat :execrows
-- DeleteSeat deletes the seat if it still has the expected version and returns the number of
-- deleted rows: 0 means no seat has this id or its version is different. A seat a ticket uses
-- can't be deleted (tickets have no ON DELETE, a foreign key error). Run it after locking the
-- venue, the hall, the layout and the section, which check the layout is a draft.
DELETE FROM seats
WHERE id = @id AND version = @version;

-- name: DeleteSeatRow :execrows
-- DeleteSeatRow deletes every seat of one row of a section, the row named by its label ignoring
-- case (as the labels' unique index compares them), and returns how many it deleted: 0 means the
-- section has no such row. It is the opposite of CreateSeats for one row, so it checks no
-- versions, like a bulk create. Run it after locking the venue, the hall, the layout and the
-- section (FOR SHARE), which check the layout is a draft.
DELETE FROM seats
WHERE section_id = @section_id AND lower(row_label) = lower(@row_label);
