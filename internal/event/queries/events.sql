-- name: CreateEvent :one
-- CreateEvent inserts a draft event and returns it. Postgres fills in id, status (draft),
-- version (1), created_at and updated_at; the lifecycle times stay NULL until the event is
-- submitted (M1 step 10). hall_id must be the layout's own hall: events_layout_id_fkey references
-- (layout_id, hall_id), so an unknown layout, or a layout of another hall, breaks it. series_id is
-- optional; an unknown one breaks events_series_id_fkey. The times are checked by the table's
-- CHECKs (events_ends_after_start and the others), and the caller recognizes each by name. A draft
-- doesn't take the hall's time slot (events_no_overlap_in_hall counts only submitted, confirmed
-- and announced events), so two drafts can be on the same evening. Run it after locking the
-- venue, the hall and the layout (FOR SHARE), which check the layout is active and keep it so
-- until the commit.
INSERT INTO events (
    layout_id, hall_id, series_id, name, description,
    starts_at, ends_at, doors_open_at, hall_reserved_from, hall_reserved_until,
    on_sale_at, off_sale_at, currency, per_customer_limit
) VALUES (
    @layout_id, @hall_id, @series_id, @name, @description,
    @starts_at, @ends_at, @doors_open_at, @hall_reserved_from, @hall_reserved_until,
    @on_sale_at, @off_sale_at, @currency, @per_customer_limit
)
RETURNING *;

-- name: GetEvent :one
-- GetEvent returns pgx.ErrNoRows if no event has this id. It returns events of every status.
SELECT * FROM events
WHERE id = @id;

-- name: GetEventForUpdate :one
-- GetEventForUpdate is GetEvent that also locks the row until the transaction ends, like
-- GetVenueForUpdate. Use it in postgres.WithTx, after locking what the event is in.
SELECT * FROM events
WHERE id = @id
FOR UPDATE;

-- name: ListEvents :many
-- ListEvents returns one page of the events with this status, by start time, with id deciding
-- between events that start together. It is keyset pagination, like ListVenues: pass the start
-- time and id of the last event of the previous page, or the zero time and the zero UUID for the
-- first page. events_status_starts_at_id_idx serves it, so a page costs the same however far in
-- it is.
SELECT * FROM events
WHERE status = @status
  AND (starts_at, id) > (@after_starts_at::timestamptz, @after_id::uuid)
ORDER BY starts_at, id
LIMIT @page_size;

-- name: ListSeriesEvents :many
-- ListSeriesEvents returns one page of the events of a series, of every status, by start time,
-- with id deciding between events that start together. It is keyset pagination, like ListEvents.
-- It returns an empty slice when there are none, or the series id is unknown: check the series to
-- tell them apart. events_series_id_starts_at_idx finds the series' events in order of start.
SELECT * FROM events
WHERE series_id = @series_id::uuid
  AND (starts_at, id) > (@after_starts_at::timestamptz, @after_id::uuid)
ORDER BY starts_at, id
LIMIT @page_size;

-- name: UpdateEvent :one
-- UpdateEvent replaces every changeable column of a draft event and adds 1 to its version, if the
-- event still has the version the change was based on (compare and set). The layout (and with it
-- the hall) and the series can change too: a draft isn't agreed with anyone yet. pgx.ErrNoRows
-- means no row matched: no event has this id, it isn't a draft, or its version is different. Run
-- it after GetEventForUpdate in the same transaction, which tells those cases apart. Changing a
-- submitted or confirmed event (back to submitted) and an announced one (a reschedule) are the
-- lifecycle's (M1 steps 10 and 11), with queries of their own. The constraints are those of
-- CreateEvent.
UPDATE events SET
    layout_id = @layout_id,
    hall_id = @hall_id,
    series_id = @series_id,
    name = @name,
    description = @description,
    starts_at = @starts_at,
    ends_at = @ends_at,
    doors_open_at = @doors_open_at,
    hall_reserved_from = @hall_reserved_from,
    hall_reserved_until = @hall_reserved_until,
    on_sale_at = @on_sale_at,
    off_sale_at = @off_sale_at,
    currency = @currency,
    per_customer_limit = @per_customer_limit,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'draft'
RETURNING *;

-- The lifecycle (M1 step 10). Each step is its own compare-and-set query: it names the status it
-- moves from (with the version), so of two requests at the same moment only one can act on it;
-- the service decides first, from the status table (event_lifecycle.go), whether the step is
-- allowed. pgx.ErrNoRows means no row matched: run them after GetEventForUpdate, which tells the
-- cases apart. The CHECKs keep the times in line with the status (events_submitted_at_matches_status
-- and the others).

-- name: SubmitEvent :one
-- SubmitEvent sends a draft to the venue: it becomes submitted, gets its submitted_at and loses
-- the reason of an earlier decline. From now on it holds the hall's time slot: an event of the
-- same hall that already holds an overlapping one breaks events_no_overlap_in_hall (23P01). That
-- is decided by the update itself, so two submits for one slot can't both get it, however close
-- together they come: the second waits for the first to commit and is then refused.
UPDATE events SET
    status = 'submitted',
    submitted_at = now(),
    decline_reason = NULL,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'draft'
RETURNING *;

-- name: WithdrawEvent :one
-- WithdrawEvent takes a submitted or confirmed event back to draft, at the organizer's request:
-- its submitted_at and confirmed_at are cleared, and it frees the hall's time slot (and, once no
-- other event of the layout is past draft, the layout).
UPDATE events SET
    status = 'draft',
    submitted_at = NULL,
    confirmed_at = NULL,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status IN ('submitted', 'confirmed')
RETURNING *;

-- name: CancelEvent :one
-- CancelEvent calls off an announced event: it becomes cancelled with cancelled_at, for good,
-- and frees the hall's time slot (cancelled events are outside events_no_overlap_in_hall's
-- WHERE). Its tickets stay, as history; bookings are refunded in M7. pgx.ErrNoRows means it
-- isn't announced or has another version: run it after GetEventForUpdate, which tells them apart.
UPDATE events SET
    status = 'cancelled',
    cancelled_at = now(),
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'announced'
RETURNING *;

-- name: ConfirmEvent :one
-- ConfirmEvent is the venue agreeing to a submitted event's date and layout: it becomes confirmed
-- and gets its confirmed_at. Its layout is frozen from now on (LayoutHasEventsPastDraft). The slot
-- stays held, as it was since the submit.
UPDATE events SET
    status = 'confirmed',
    confirmed_at = now(),
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'submitted'
RETURNING *;

-- name: DeclineEvent :one
-- DeclineEvent is the venue saying no to a submitted event: it goes back to draft with the reason,
-- for the organizer, loses its submitted_at and frees the hall's time slot. The next submit
-- clears the reason.
UPDATE events SET
    status = 'draft',
    submitted_at = NULL,
    decline_reason = @decline_reason,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'submitted'
RETURNING *;

-- name: AnnounceEvent :one
-- AnnounceEvent makes a confirmed event public: it becomes announced and gets its announced_at.
-- Run it after the checks below, with the event and its layout's tree locked.
UPDATE events SET
    status = 'announced',
    announced_at = now(),
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'confirmed'
RETURNING *;

-- name: RescheduleEvent :one
-- RescheduleEvent changes the times of an announced event, which stays announced, and sets
-- rescheduled_at. Its tickets stay valid for the new date. The new time is checked against the
-- hall's other events by the update itself (events_no_overlap_in_hall, 23P01), as for a submit, so
-- two changes at the same moment can't both take one evening. The times are checked by the table's
-- CHECKs too, like UpdateEvent's.
UPDATE events SET
    starts_at = @starts_at,
    ends_at = @ends_at,
    doors_open_at = @doors_open_at,
    hall_reserved_from = @hall_reserved_from,
    hall_reserved_until = @hall_reserved_until,
    on_sale_at = @on_sale_at,
    off_sale_at = @off_sale_at,
    rescheduled_at = now(),
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version AND status = 'announced'
RETURNING *;

-- What announcing checks (M1 step 10), each listing what is wrong, so the organizer sees every
-- problem at once. Run them with the event locked FOR UPDATE: its tiers, prices and tickets only
-- change with it locked. The sections can't change either: the layout is active and locked FOR
-- SHARE.

-- name: ListEmptyTiers :many
-- ListEmptyTiers returns the names of the event's tiers without tickets: no seats or places were
-- given to them, so they would show with nothing to buy. tickets_tier_id_status_idx finds a
-- tier's tickets.
SELECT t.name FROM ticket_tiers t
WHERE t.event_id = @event_id
  AND NOT EXISTS (SELECT 1 FROM tickets tk WHERE tk.tier_id = t.id)
ORDER BY t.created_at, t.id;

-- name: ListUnpricedTiers :many
-- ListUnpricedTiers returns the names of the event's tiers sold as single tickets (single or
-- shared) that have no price: nothing could be bought in them. A pass_only tier has no prices.
SELECT t.name FROM ticket_tiers t
WHERE t.event_id = @event_id AND t.sold_via IN ('single', 'shared')
  AND NOT EXISTS (SELECT 1 FROM tier_prices p WHERE p.tier_id = t.id)
ORDER BY t.created_at, t.id;

-- name: ListUnusedPassOnlyTiers :many
-- ListUnusedPassOnlyTiers returns the names of the event's pass_only tiers no pass takes tickets
-- from: their tickets could never be sold. pass_events_tier_id_idx finds the uses.
SELECT t.name FROM ticket_tiers t
WHERE t.event_id = @event_id AND t.sold_via = 'pass_only'
  AND NOT EXISTS (SELECT 1 FROM pass_events pe WHERE pe.tier_id = t.id)
ORDER BY t.created_at, t.id;

-- name: ListOverfullSections :many
-- ListOverfullSections returns the standing sections that have more of the event's tickets, of
-- all tiers together, than their capacity. Places are checked against it when they are given, but
-- a capacity lowered later (in a layout set back to draft and activated again) is only found here.
-- The tickets are found through the event's tiers (tickets_tier_id_status_idx).
SELECT s.name, s.capacity, count(*) AS tickets
FROM ticket_tiers tt
JOIN tickets t ON t.tier_id = tt.id
JOIN sections s ON s.id = t.section_id
WHERE tt.event_id = @event_id AND s.kind = 'standing'
GROUP BY s.id, s.name, s.capacity, s.position
HAVING count(*) > s.capacity
ORDER BY s.position, s.id;

-- name: CountEventTickets :one
-- CountEventTickets counts all the event's tickets, seated and standing, of every tier: an event
-- needs some to be announced, and the hall's capacity has to hold them.
SELECT count(*) FROM ticket_tiers tt
JOIN tickets t ON t.tier_id = tt.id
WHERE tt.event_id = @event_id;

-- name: DeleteEvent :execrows
-- DeleteEvent deletes the event if it still has the expected version and isn't announced or
-- cancelled, and returns the number of deleted rows: 0 means no event has this id, its version is
-- different, or it has been announced (then it may have sold tickets, and stays for history; it
-- is cancelled instead, M1 step 11). An event that isn't announced has sold nothing, so it can go.
-- Its tiers, ticket types, prices and holds go with it (ON DELETE CASCADE); its tickets refuse
-- (no ON DELETE), so run it after GetEventForUpdate and DeleteEventTickets in the same
-- transaction, which also tell the cases apart.
DELETE FROM events
WHERE id = @id AND version = @version AND status IN ('draft', 'submitted', 'confirmed');

-- The questions the venue tree asks about its events (M1 step 8). Each is a yes or no, answered
-- from the first matching row. "Upcoming" means held, or still to be held: submitted, confirmed
-- or announced, and not yet over (the hall reservation's end when there is one, else the show's).
-- Drafts never count: they hold nothing, and can't be submitted while their layout isn't active.

-- name: LayoutHasEventsPastDraft :one
-- LayoutHasEventsPastDraft reports whether any event of the layout has left the draft stage:
-- submitted, confirmed, announced or cancelled, past ones too. Deactivating the layout is
-- refused then: a submitted event asks the venue for this exact setup, and from confirmed on the
-- layout is frozen for good (sold tickets point at its seats); a copy changes it (M1 step 11).
-- events_layout_id_starts_at_idx finds the layout's events.
SELECT EXISTS (
    SELECT 1 FROM events WHERE layout_id = @layout_id AND status <> 'draft'
);

-- name: LayoutHasUpcomingEvents :one
-- LayoutHasUpcomingEvents reports whether the layout has an upcoming event. Archiving it is
-- refused then; past and cancelled events don't block it, since archiving keeps their history.
SELECT EXISTS (
    SELECT 1 FROM events
    WHERE layout_id = @layout_id
      AND status IN ('submitted', 'confirmed', 'announced')
      AND coalesce(hall_reserved_until, ends_at) > now()
);

-- name: HallHasUpcomingEvents :one
-- HallHasUpcomingEvents is LayoutHasUpcomingEvents for every layout of a hall. The no-overlap
-- rule's GiST index (hall_id first) finds the hall's events.
SELECT EXISTS (
    SELECT 1 FROM events
    WHERE hall_id = @hall_id
      AND status IN ('submitted', 'confirmed', 'announced')
      AND coalesce(hall_reserved_until, ends_at) > now()
);

-- name: VenueHasUpcomingEvents :one
-- VenueHasUpcomingEvents is HallHasUpcomingEvents for every hall of a venue.
SELECT EXISTS (
    SELECT 1 FROM events e
    JOIN halls h ON h.id = e.hall_id
    WHERE h.venue_id = @venue_id
      AND e.status IN ('submitted', 'confirmed', 'announced')
      AND coalesce(e.hall_reserved_until, e.ends_at) > now()
);

-- name: VenueHasConfirmedEvents :one
-- VenueHasConfirmedEvents reports whether any event of the venue's halls was ever confirmed (it
-- is confirmed, announced or cancelled now, past ones too). The venue's place (its address,
-- location and time zone) can't change then: those events took place, or will, at that address,
-- and their times are shown in that time zone. A venue that moves is a new venue.
SELECT EXISTS (
    SELECT 1 FROM events e
    JOIN halls h ON h.id = e.hall_id
    WHERE h.venue_id = @venue_id
      AND e.status IN ('confirmed', 'announced', 'cancelled')
);