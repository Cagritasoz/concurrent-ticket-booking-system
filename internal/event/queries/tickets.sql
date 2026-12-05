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
