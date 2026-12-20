-- Seated tickets: putting seats in a tier creates one ticket per seat, in bulk.
--
-- A request names seats two ways, and the queries take both: section_ids (every seat of these
-- sections) and seat_ids (these seats). Either array may be empty. A seat named both ways counts
-- once. Every change runs in a transaction that first locks the event (GetEventForUpdate, through
-- the service's lockTicketSetup), so two admins can't give out the same seats at once.

-- name: ListInvalidSeatedSections :many
-- ListInvalidSeatedSections returns the requested section ids that aren't seated sections of the
-- layout (unknown, of another layout, or standing), so the service can name them in a field
-- error. Empty means every section is fine.
SELECT requested.id::uuid AS id
FROM unnest(@section_ids::uuid[]) AS requested(id)
WHERE NOT EXISTS (
    SELECT 1 FROM sections s
    WHERE s.id = requested.id AND s.layout_id = @layout_id AND s.kind = 'seated'
);

-- name: ListInvalidSeats :many
-- ListInvalidSeats returns the requested seat ids that aren't seats of the layout (unknown, or of
-- another layout). Only seated sections have seats, so it needs no check of the kind.
SELECT requested.id::uuid AS id
FROM unnest(@seat_ids::uuid[]) AS requested(id)
WHERE NOT EXISTS (
    SELECT 1 FROM seats s
    JOIN sections sec ON sec.id = s.section_id
    WHERE s.id = requested.id AND sec.layout_id = @layout_id
);

-- name: CountSelectedSeats :one
-- CountSelectedSeats counts the seats a request names, each once, to refuse a request over the
-- limit before it writes anything. seats_section_id_position_key finds a section's seats, and
-- the primary key single seats.
SELECT count(*) FROM seats s
WHERE s.section_id = ANY(@section_ids::uuid[]) OR s.id = ANY(@seat_ids::uuid[]);

-- name: ListSelectedSeatsInOtherTiers :many
-- ListSelectedSeatsInOtherTiers returns the first max_rows of the requested seats that already
-- have a ticket of the event in another tier, in seat-map order, with total, the number of all
-- of them. Without "move", any is a conflict, and the service names these in its message.
-- tickets_seat_id_event_id_key finds each seat's ticket.
SELECT sec.name AS section_name, s.row_label, s.seat_label, tt.name AS tier_name,
       count(*) OVER () AS total
FROM seats s
JOIN sections sec ON sec.id = s.section_id
JOIN tickets t ON t.seat_id = s.id AND t.event_id = @event_id
JOIN ticket_tiers tt ON tt.id = t.tier_id
WHERE (s.section_id = ANY(@section_ids::uuid[]) OR s.id = ANY(@seat_ids::uuid[]))
  AND t.tier_id <> @tier_id
ORDER BY sec.name, s.row_position, s.seat_position
LIMIT sqlc.arg(max_rows)::integer;

-- name: CreateSeatedTickets :execrows
-- CreateSeatedTickets puts the requested seats in the tier: one available ticket per seat that
-- has none in the event yet, in one INSERT ... SELECT, and returns how many it created. A seat
-- that already has a ticket (in this tier or another) is skipped (ON CONFLICT on
-- tickets_seat_id_event_id_key), so a repeated request creates nothing. Seats outside the
-- layout's seated sections are never selected, whatever the arrays say. A tier that isn't seated
-- or isn't the event's breaks tickets_tier_id_fkey.
INSERT INTO tickets (event_id, tier_id, kind, section_id, seat_id)
SELECT @event_id::uuid, @tier_id::uuid, 'seated', s.section_id, s.id
FROM seats s
JOIN sections sec ON sec.id = s.section_id
WHERE (s.section_id = ANY(@section_ids::uuid[]) OR s.id = ANY(@seat_ids::uuid[]))
  AND sec.layout_id = @layout_id AND sec.kind = 'seated'
ON CONFLICT (seat_id, event_id) DO NOTHING;

-- name: MoveSeatedTickets :execrows
-- MoveSeatedTickets moves the tickets of the requested seats that are in another tier of the
-- event to this one, and returns how many it moved: the "move": true of a request. A ticket keeps
-- its id and status. Before the event is announced nothing is sold, so every ticket can move;
-- after it, sold tickets never move (M1 step 11). tickets_seat_id_event_id_key and
-- tickets_section_id_event_id_idx find them.
UPDATE tickets t SET
    tier_id = @tier_id,
    updated_at = now()
WHERE t.event_id = @event_id AND t.kind = 'seated' AND t.tier_id <> @tier_id
  AND (t.section_id = ANY(@section_ids::uuid[]) OR t.seat_id = ANY(@seat_ids::uuid[]));

-- name: DeleteSeatedTickets :execrows
-- DeleteSeatedTickets takes the requested seats out of the tier: it deletes their tickets of that
-- tier and returns how many. Seats in other tiers, or in none, are left alone. Only before the
-- event is announced: after it, taking a seat out of sale kills its ticket instead, so sold
-- history stays (M1 step 11).
DELETE FROM tickets t
WHERE t.event_id = @event_id AND t.tier_id = @tier_id AND t.kind = 'seated'
  AND (t.section_id = ANY(@section_ids::uuid[]) OR t.seat_id = ANY(@seat_ids::uuid[]));

-- name: ListSplitSections :many
-- ListSplitSections returns the first max_rows sections, among the requested ones and those of
-- the requested seats, whose tickets in the event are in more than one tier while one of those
-- tiers is sold as whole sections (sold_as = 'section'), in the layout's order, each with the
-- names of its tiers and with total, the number of all of them. A table sold whole has all its
-- tickets in that one tier, which no CHECK can say, since it is about many rows: the service runs
-- this after writing, with the event locked, and an answer that isn't empty rolls everything
-- back. tickets_section_id_event_id_idx finds the sections' tickets.
SELECT sec.name AS section_name,
       array_agg(DISTINCT tt.name ORDER BY tt.name)::text[] AS tier_names,
    count(*) OVER () AS total
FROM tickets t
         JOIN sections sec ON sec.id = t.section_id
         JOIN ticket_tiers tt ON tt.id = t.tier_id
WHERE t.event_id = @event_id
  AND (t.section_id = ANY(@section_ids::uuid[])
    OR t.section_id IN (SELECT s.section_id FROM seats s WHERE s.id = ANY(@seat_ids::uuid[])))
GROUP BY sec.id
HAVING count(DISTINCT t.tier_id) > 1 AND bool_or(tt.sold_as = 'section')
ORDER BY sec.position, sec.name
    LIMIT sqlc.arg(max_rows)::integer;

-- name: DeleteTierTickets :execrows
-- DeleteTierTickets deletes every ticket of the tier, before the tier itself: tickets have no
-- ON DELETE, so a tier with tickets can't be deleted otherwise. tickets_tier_id_status_idx finds
-- them.
DELETE FROM tickets
WHERE tier_id = @tier_id;

-- name: DeleteEventTickets :execrows
-- DeleteEventTickets deletes every ticket of the event, before a draft event is deleted, for the
-- same reason. It finds them through the event's tiers (tickets_tier_id_status_idx), since no
-- index of tickets starts with event_id.
DELETE FROM tickets
WHERE tier_id IN (SELECT tt.id FROM ticket_tiers tt WHERE tt.event_id = @event_id);

-- Standing tickets: a standing tier is given a number of places in a standing section, one
-- ticket per place, with no seat. Setting the number creates or deletes the difference.

-- name: CountTierPlaces :one
-- CountTierPlaces counts the tier's tickets in the section: how many places of it the tier has.
-- tickets_section_id_event_id_idx finds the section's tickets.
SELECT count(*) FROM tickets
WHERE section_id = @section_id AND tier_id = @tier_id;

-- name: CountSectionPlaces :one
-- CountSectionPlaces counts the section's tickets in the event, of every tier: what its capacity
-- has to hold. Run it with the event locked, so no tier changes its places until the commit.
SELECT count(*) FROM tickets
WHERE section_id = @section_id AND event_id = @event_id;

-- name: CreateStandingTickets :execrows
-- CreateStandingTickets gives the standing tier places more places in the standing section: one
-- available ticket each, in one INSERT ... SELECT from generate_series, and returns how many it
-- created. A tier or section that isn't standing, or a tier of another event, breaks
-- tickets_tier_id_fkey or tickets_section_id_fkey. That the section is in the event's layout and
-- that its tickets fit its capacity are the service's checks.
INSERT INTO tickets (event_id, tier_id, kind, section_id)
SELECT @event_id::uuid, @tier_id::uuid, 'standing', @section_id::uuid
FROM generate_series(1, sqlc.arg(places)::integer);

-- name: DeleteStandingTickets :execrows
-- DeleteStandingTickets takes places away from the tier in the section: it deletes up to places
-- of its available tickets there, the newest first, and returns how many. Before the event is
-- announced every ticket is available; after it, taking places off sale kills them instead (M1
-- step 11).
DELETE FROM tickets
WHERE id IN (
    SELECT t.id FROM tickets t
    WHERE t.section_id = @section_id AND t.tier_id = @tier_id AND t.status = 'available'
    ORDER BY t.created_at DESC, t.id
    LIMIT sqlc.arg(places)::integer
);

-- name: ListTierPlaces :many
-- ListTierPlaces returns, for each section where the tier has places, the section, its capacity
-- and how many places the tier has, in the layout's order. A tier without places gives an empty
-- slice. tickets_tier_id_status_idx finds the tier's tickets.
SELECT sec.id AS section_id, sec.name AS section_name, sec.capacity::integer AS capacity,
       count(*) AS places
FROM tickets t
JOIN sections sec ON sec.id = t.section_id
WHERE t.tier_id = @tier_id
GROUP BY sec.id
ORDER BY sec.position, sec.name;

-- name: EventHasTickets :one
-- EventHasTickets reports whether the event has any ticket. An event with tickets keeps its
-- layout, since they are in its sections. Lock the event (FOR UPDATE) first, so that no ticket
-- can be created between this check and the change it is for. It finds them through the event's
-- tiers (tickets_tier_id_status_idx), as DeleteEventTickets does.
SELECT EXISTS (
    SELECT 1 FROM tickets
    WHERE tier_id IN (SELECT tt.id FROM ticket_tiers tt WHERE tt.event_id = @event_id)
);

-- The event's tickets, for admins to see what it offers (M1 step 10).

-- name: ListEventTickets :many
-- ListEventTickets returns one page of the event's tickets in the layout's order: by section
-- (position, then name), then row and seat position, with id deciding between the places of a
-- standing section, which have no seat (their positions count as 0). Each comes with its tier,
-- section and seat, and the sort values a cursor needs. tier_id and section_id, when not null,
-- keep only that tier's or section's tickets. It is keyset pagination, like ListEvents: pass the
-- sort values of the last ticket of the previous page, or zeros, '' and the zero UUID for the
-- first page (section positions start at 1). No index of tickets starts with event_id, so they
-- are found through the event's tiers (tickets_tier_id_status_idx), as DeleteEventTickets does.
-- The sort spans tickets, sections and seats, so Postgres sorts the event's tickets for each page:
-- fine for one event, even a stadium's.
SELECT t.id, t.kind, t.status, t.tier_id, tt.name AS tier_name,
       t.section_id, sec.name AS section_name, sec.position AS section_position,
       t.seat_id, s.row_label, s.seat_label,
       COALESCE(s.row_position, 0)::integer AS row_position,
       COALESCE(s.seat_position, 0)::integer AS seat_position
FROM tickets t
JOIN ticket_tiers tt ON tt.id = t.tier_id
JOIN sections sec ON sec.id = t.section_id
LEFT JOIN seats s ON s.id = t.seat_id
WHERE t.tier_id IN (SELECT et.id FROM ticket_tiers et WHERE et.event_id = @event_id)
  AND (sqlc.narg(tier_id)::uuid IS NULL OR t.tier_id = sqlc.narg(tier_id)::uuid)
  AND (sqlc.narg(section_id)::uuid IS NULL OR t.section_id = sqlc.narg(section_id)::uuid)
  AND (sec.position, sec.name, COALESCE(s.row_position, 0), COALESCE(s.seat_position, 0), t.id)
    > (sqlc.arg(after_section_position)::integer, sqlc.arg(after_section_name)::text,
       sqlc.arg(after_row_position)::integer, sqlc.arg(after_seat_position)::integer,
       sqlc.arg(after_id)::uuid)
ORDER BY sec.position, sec.name, COALESCE(s.row_position, 0), COALESCE(s.seat_position, 0), t.id
LIMIT sqlc.arg(page_size)::integer;
