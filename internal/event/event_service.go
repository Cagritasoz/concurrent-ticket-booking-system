package event

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// EventService holds the rules for events, like LayoutService for layouts. It is safe for
// concurrent use; one instance serves every request. In M1 step 8 it creates and changes drafts;
// the lifecycle (submit, confirm, announce, ...) comes in M1 step 10.
//
// An event is created in, or moved to, an active layout of an active hall and venue. The layout's
// tree is locked with shared locks (FOR SHARE) while it is checked, the parent before the child as
// everywhere, so the layout can't be deactivated or archived before the event is stored.
type EventService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
	now     func() time.Time // the clock "in the future" is checked against
}

// NewEventService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewEventService(pool *pgxpool.Pool) *EventService {
	return &EventService{pool: pool, queries: eventdb.New(pool), now: time.Now}
}

// Get returns the event with this id, of any status, or ErrEventNotFound.
func (s *EventService) Get(ctx context.Context, id uuid.UUID) (Event, error) {
	row, err := s.queries.GetEvent(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, ErrEventNotFound
	}
	if err != nil {
		return Event{}, fmt.Errorf("get event %s: %w", id, err)
	}
	return toEvent(row), nil
}

// Create checks the input and stores it as a new draft event in its layout. It fails, storing
// nothing, with a *ValidationError for invalid input (also for a layout_id no layout has or a
// series_id no series has: the body names it, so it is the body's problem, not a missing resource),
// or ErrVenueArchived, ErrHallArchived, ErrLayoutArchived or ErrLayoutNotActive if the layout or
// what it is in isn't active.
func (s *EventService) Create(ctx context.Context, in EventInput) (Event, error) {
	in, err := in.clean(s.now(), true)
	if err != nil {
		return Event{}, err
	}

	var created Event
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		layout, err := lockActiveLayout(ctx, q, in.LayoutID)
		if err != nil {
			return err
		}
		row, err := q.CreateEvent(ctx, toEventParams(layout.HallID, in))
		if postgres.IsForeignKeyViolation(err, "events_series_id_fkey") {
			return unknownSeries()
		}
		if err != nil {
			// events_layout_id_fkey can't break (the layout is locked, and the hall is the
			// layout's), nor can the CHECKs (clean checked them): either would be our bug.
			return fmt.Errorf("create event: %w", err)
		}
		created = toEvent(row)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return created, nil
}

// The page sizes of List, as for venues.
const (
	DefaultEventPageSize = 20
	MaxEventPageSize     = 100
)

// EventCursor is a position in the event list, which is sorted by start time and then id, like
// VenueCursor: a page starts right after it.
type EventCursor struct {
	StartsAt time.Time
	ID       uuid.UUID
}

// EventPage is one page of events. Next is where the next page starts, nil on the last page.
type EventPage struct {
	Events []Event
	Next   *EventCursor
}

// List returns up to limit events with this status, by start time (then id), starting after the
// cursor; a nil cursor starts at the beginning. It is keyset pagination, as VenueService.List
// explains. An unknown status, or a limit outside 1..MaxEventPageSize, is a *ValidationError.
func (s *EventService) List(ctx context.Context, status EventStatus, after *EventCursor, limit int) (EventPage, error) {
	var problems fieldErrors
	switch status {
	case EventDraft, EventSubmitted, EventConfirmed, EventAnnounced, EventCancelled:
	default:
		problems.add("status", fmt.Sprintf("must be %s, %s, %s, %s or %s",
			EventDraft, EventSubmitted, EventConfirmed, EventAnnounced, EventCancelled))
	}
	if limit < 1 || limit > MaxEventPageSize {
		problems.add("limit", fmt.Sprintf("must be between 1 and %d", MaxEventPageSize))
	}
	if len(problems) > 0 {
		return EventPage{}, &ValidationError{Fields: problems}
	}

	// One row more than asked for tells whether another page follows, as in VenueService.List.
	// Without a cursor the zero time and UUID come before every event.
	params := eventdb.ListEventsParams{Status: string(status), PageSize: int32(limit + 1)}
	if after != nil {
		params.AfterStartsAt, params.AfterID = after.StartsAt, after.ID
	}
	rows, err := s.queries.ListEvents(ctx, params)
	if err != nil {
		return EventPage{}, fmt.Errorf("list events: %w", err)
	}
	return toEventPage(rows, limit), nil
}

// ListBySeries returns up to limit events of the series, of every status, by start time (then id),
// in the pages of List. An unknown series is ErrSeriesNotFound, and a limit outside
// 1..MaxEventPageSize a *ValidationError.
func (s *EventService) ListBySeries(ctx context.Context, seriesID uuid.UUID, after *EventCursor, limit int) (EventPage, error) {
	if limit < 1 || limit > MaxEventPageSize {
		return EventPage{}, &ValidationError{Fields: []FieldError{
			{Field: "limit", Message: fmt.Sprintf("must be between 1 and %d", MaxEventPageSize)},
		}}
	}
	// No rows come back both for an empty series and for an unknown one, so the series is read
	// first to tell them apart, as in HallService.List.
	if _, err := s.queries.GetSeries(ctx, seriesID); errors.Is(err, pgx.ErrNoRows) {
		return EventPage{}, ErrSeriesNotFound
	} else if err != nil {
		return EventPage{}, fmt.Errorf("get series %s: %w", seriesID, err)
	}

	params := eventdb.ListSeriesEventsParams{SeriesID: seriesID, PageSize: int32(limit + 1)}
	if after != nil {
		params.AfterStartsAt, params.AfterID = after.StartsAt, after.ID
	}
	rows, err := s.queries.ListSeriesEvents(ctx, params)
	if err != nil {
		return EventPage{}, fmt.Errorf("list events of series %s: %w", seriesID, err)
	}
	return toEventPage(rows, limit), nil
}

// toEventPage turns the rows of a list query, which asked for one more than limit, into a page:
// the extra row only tells that another page follows.
func toEventPage(rows []eventdb.Event, limit int) EventPage {
	var page EventPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &EventCursor{StartsAt: last.StartsAt, ID: last.ID}
	}
	page.Events = make([]Event, len(rows))
	for i, row := range rows {
		page.Events[i] = toEvent(row)
	}
	return page
}

// Update changes the draft event with this id and returns it as stored, like LayoutService.Update:
// change gets the event's current values, and the result is checked with the rules of Create
// (the start must be in the future only if it changed: a draft whose date has passed can still be
// renamed, but not moved into the past). It fails, storing nothing, with ErrEventNotFound,
// ErrVersionMismatch, ErrEventNotDraft, an error from change, a *ValidationError (also for an
// unknown series_id), ErrEventHasPrices (the currency changes while a tier has a price),
// ErrEventHasTickets (the layout changes while the event has tickets), or (when the layout
// changes) the errors of Create about the new layout.
//
// In one transaction: the event is read without a lock, its version and status checked and the
// change applied; if the layout changes, the new layout's tree is locked and checked (the parent
// before the child); then the event is locked (FOR UPDATE) and its version checked again, so a
// change made between the read and the lock is a version mismatch, never overwritten.
func (s *EventService) Update(ctx context.Context, id uuid.UUID, version int, change func(in *EventInput) error) (Event, error) {
	expected := toVersion(version)
	var updated Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetEvent(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEventNotFound
		}
		if err != nil {
			return fmt.Errorf("get event %s: %w", id, err)
		}
		if err := checkDraftVersion(row, expected); err != nil {
			return err
		}

		current := toEvent(row)
		in := current.input()
		if err := change(&in); err != nil {
			return err
		}
		in, err = in.clean(s.now(), !in.StartsAt.Equal(current.StartsAt))
		if err != nil {
			return err
		}

		hallID := row.HallID
		if in.LayoutID != row.LayoutID {
			layout, err := lockActiveLayout(ctx, q, in.LayoutID)
			if err != nil {
				return err
			}
			hallID = layout.HallID
		}

		row, err = q.GetEventForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEventNotFound // deleted between the first read and the lock
		}
		if err != nil {
			return fmt.Errorf("lock event %s: %w", id, err)
		}
		if err := checkDraftVersion(row, expected); err != nil {
			return err
		}
		if in.Currency != row.Currency {
			// Prices are amounts in the currency. The event is locked, and a price is only created
			// with it locked, so none can be added between this check and the commit.
			hasPrices, err := q.EventHasTierPrices(ctx, id)
			if err != nil {
				return fmt.Errorf("check prices of event %s: %w", id, err)
			}
			if hasPrices {
				return ErrEventHasPrices
			}
		}
		if in.LayoutID != row.LayoutID {
			// Tickets are in the old layout's sections and seats. Tickets are only created with the
			// event locked too, so none can be added between this check and the commit.
			hasTickets, err := q.EventHasTickets(ctx, id)
			if err != nil {
				return fmt.Errorf("check tickets of event %s: %w", id, err)
			}
			if hasTickets {
				return ErrEventHasTickets
			}
			// A same_seat pass keeps one seat for all its events, so they stay in one layout. A
			// pass only gains an event with it locked, so none can join between this check and the commit.
			inSameSeatPass, err := q.EventInSameSeatPass(ctx, id)
			if err != nil {
				return fmt.Errorf("check same_seat passes of event %s: %w", id, err)
			}
			if inSameSeatPass {
				return ErrEventInSameSeatPass
			}
		}

		p := toEventParams(hallID, in)
		stored, err := q.UpdateEvent(ctx, eventdb.UpdateEventParams{
			ID: id, Version: row.Version, LayoutID: p.LayoutID, HallID: p.HallID, SeriesID: p.SeriesID,
			Name: p.Name, Description: p.Description, StartsAt: p.StartsAt, EndsAt: p.EndsAt,
			DoorsOpenAt: p.DoorsOpenAt, HallReservedFrom: p.HallReservedFrom, HallReservedUntil: p.HallReservedUntil,
			OnSaleAt: p.OnSaleAt, OffSaleAt: p.OffSaleAt, Currency: p.Currency, PerCustomerLimit: p.PerCustomerLimit,
		})
		if postgres.IsForeignKeyViolation(err, "events_series_id_fkey") {
			return unknownSeries()
		}
		if postgres.IsForeignKeyViolation(err, "pass_events_event_id_fkey") {
			// A pass covers events of its series in its currency, and its foreign key holds both
			// in place. Postgres checks with the rows locked, so a pass gaining the event at the
			// same moment can't slip past.
			return ErrEventHasPasses
		}
		if err != nil {
			return fmt.Errorf("update event %s: %w", id, err)
		}
		updated = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return updated, nil
}

// checkDraftVersion returns ErrVersionMismatch if the event has another version, or
// ErrEventNotDraft if it isn't a draft. The version comes first, as everywhere: moving an event
// out of draft changes its version, so a caller who missed that should read it again first.
func checkDraftVersion(row eventdb.Event, expected int32) error {
	if row.Version != expected {
		return ErrVersionMismatch
	}
	if EventStatus(row.Status) != EventDraft {
		return ErrEventNotDraft
	}
	return nil
}

// Delete removes the event with this id. Anything not yet announced can be deleted, since nothing
// is sold before announcing; it fails with ErrEventNotFound, ErrVersionMismatch, or
// ErrEventAnnounced for an announced or cancelled event (cancel it instead, M1 step 11). Its
// tickets are deleted first (they have no ON DELETE), then the event with its tiers, ticket
// types, prices and holds.
//
// The event is locked (FOR UPDATE) for that, so no ticket can be created between the two
// deletes: TicketService locks the event too. The layout isn't locked: an event's deletion
// doesn't depend on its layout's state.
func (s *EventService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetEventForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEventNotFound
		}
		if err != nil {
			return fmt.Errorf("lock event %s: %w", id, err)
		}
		if row.Version != toVersion(version) {
			return ErrVersionMismatch
		}
		switch EventStatus(row.Status) {
		case EventAnnounced, EventCancelled:
			return ErrEventAnnounced
		}

		if _, err := q.DeleteEventTickets(ctx, id); err != nil {
			return fmt.Errorf("delete tickets of event %s: %w", id, err)
		}
		// A pass's event and tier have no ON DELETE: the event is refused while a pass covers it.
		// Postgres checks with the rows locked, so a pass gaining the event at the same moment
		// can't slip past. The pass's tier is in this event and goes with it, so both keys break
		// at once and Postgres names the first it checks: today the event's (tested); the tier's
		// is mapped too so a change of that order can't turn the refusal into a 500.
		_, err = q.DeleteEvent(ctx, eventdb.DeleteEventParams{ID: id, Version: row.Version})
		if postgres.IsForeignKeyViolation(err, "pass_events_event_id_fkey") ||
			postgres.IsForeignKeyViolation(err, "pass_events_tier_id_fkey") {
			return ErrEventHasPasses
		}
		if err != nil {
			return fmt.Errorf("delete event %s: %w", id, err)
		}
		return nil // exactly one row: the event is locked and its version and status were checked
	})
}

// unknownSeries is the error for a series_id no series has, decided by
// events_series_id_fkey and not by a SELECT, so a series deleted at the same moment can't be missed.
func unknownSeries() error {
	return &ValidationError{Fields: []FieldError{{Field: "series_id", Message: "no series has this id"}}}
}

// lockActiveLayout is how an event checks the layout it is created in or moved to, in the
// transaction of q: lockHall locks the venue and then the hall, and the layout is then locked
// too, all with shared locks (FOR SHARE), the parent before the child, and returned. It fails with
// ErrLayoutNotFound, ErrVenueArchived, ErrHallArchived, ErrLayoutArchived or ErrLayoutNotActive
// (a draft: events are only created in layouts that passed Activate's checks), topmost first.
// An unknown layout is a *ValidationError on layout_id: the request body names it.
func lockActiveLayout(ctx context.Context, q *eventdb.Queries, layoutID uuid.UUID) (eventdb.Layout, error) {
	unknown := &ValidationError{Fields: []FieldError{{Field: "layout_id", Message: "no layout has this id"}}}

	layout, err := q.GetLayout(ctx, layoutID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Layout{}, unknown
	}
	if err != nil {
		return eventdb.Layout{}, fmt.Errorf("get layout %s: %w", layoutID, err)
	}
	// As in LayoutService.change: the hall id comes from the layout, so a missing hall was
	// deleted after the read above, and the layout with it.
	if err := lockHall(ctx, q, layout.HallID); errors.Is(err, ErrHallNotFound) {
		return eventdb.Layout{}, unknown
	} else if err != nil {
		return eventdb.Layout{}, err
	}

	layout, err = q.GetLayoutForShare(ctx, layoutID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Layout{}, unknown // deleted between the first read and the lock
	}
	if err != nil {
		return eventdb.Layout{}, fmt.Errorf("lock layout %s: %w", layoutID, err)
	}
	switch LayoutStatus(layout.Status) {
	case LayoutArchived:
		return eventdb.Layout{}, ErrLayoutArchived
	case LayoutDraft:
		return eventdb.Layout{}, ErrLayoutNotActive
	}
	return layout, nil
}

// toEventParams converts a cleaned input into the create query's parameters, in the layout's hall.
func toEventParams(hallID uuid.UUID, in EventInput) eventdb.CreateEventParams {
	p := eventdb.CreateEventParams{
		LayoutID: in.LayoutID, HallID: hallID, SeriesID: in.SeriesID, Name: in.Name, Description: in.Description,
		StartsAt: in.StartsAt, EndsAt: in.EndsAt, DoorsOpenAt: in.DoorsOpenAt,
		HallReservedFrom: in.HallReservedFrom, HallReservedUntil: in.HallReservedUntil,
		OnSaleAt: in.OnSaleAt, OffSaleAt: in.OffSaleAt, Currency: in.Currency,
	}
	if in.PerCustomerLimit != nil {
		p.PerCustomerLimit = new(int32(*in.PerCustomerLimit)) // clean checked it fits
	}
	return p
}
