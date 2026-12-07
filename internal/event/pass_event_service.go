package event

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// PassEventService holds the rules for the events a pass covers. It is safe for concurrent use;
// one instance serves every request.
//
// The events and tiers of a draft pass change. Every change locks the pass first (FOR UPDATE,
// through lockPassSetup), then the event (FOR SHARE), then the row: the parent before the child.
// With the event locked, neither it nor its tiers can change until the commit (every tier change
// locks the event FOR UPDATE), so the checks below stay true. A tier switching between pass_only
// and shared locks the event and then updates this table's rows (ON UPDATE CASCADE), so the event
// always comes before the row, or the two could wait for each other.
//
// The composite foreign keys of migration 15 enforce the same rules in the database; the checks
// here run first to say which rule an id breaks.
type PassEventService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewPassEventService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewPassEventService(pool *pgxpool.Pool) *PassEventService {
	return &PassEventService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the row of an event the pass covers, or ErrPassEventNotFound.
func (s *PassEventService) Get(ctx context.Context, passID, eventID uuid.UUID) (PassEvent, error) {
	row, err := s.queries.GetPassEvent(ctx, eventdb.GetPassEventParams{PassID: passID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return PassEvent{}, ErrPassEventNotFound
	}
	if err != nil {
		return PassEvent{}, fmt.Errorf("get event %s of pass %s: %w", eventID, passID, err)
	}
	return toPassEvent(row), nil
}

// Create adds an event to the pass, with the tier its ticket comes from there. It fails, storing
// nothing, with a *ValidationError (event_id or tier_id: left out, unknown, of another series,
// currency or event, of another kind), ErrPassNotFound, ErrPassSetupLocked, ErrEventCancelled,
// ErrTierNotSoldViaPasses, ErrPassLayoutMismatch or ErrPassCoversEvent.
func (s *PassEventService) Create(ctx context.Context, passID uuid.UUID, in PassEventInput) (PassEvent, error) {
	if err := in.clean(); err != nil {
		return PassEvent{}, err
	}

	var created PassEvent
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		pass, err := lockPassSetup(ctx, q, passID)
		if err != nil {
			return err
		}
		ev, err := q.GetEventForShare(ctx, in.EventID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fieldError("event_id", "no event has this id")
		}
		if err != nil {
			return fmt.Errorf("lock event %s: %w", in.EventID, err)
		}
		if err := checkPassEvent(pass, ev); err != nil {
			return err
		}
		tier, err := checkPassTier(ctx, q, pass, ev, in.TierID)
		if err != nil {
			return err
		}
		if err := checkPassLayout(ctx, q, pass, ev); err != nil {
			return err
		}

		row, err := q.CreatePassEvent(ctx, eventdb.CreatePassEventParams{
			PassID: passID, EventID: in.EventID, TierID: in.TierID, SeriesID: pass.SeriesID,
			Currency: pass.Currency, Kind: pass.Kind, TierSoldVia: tier.SoldVia,
		})
		if postgres.IsUniqueViolation(err, "pass_events_pkey") {
			return ErrPassCoversEvent
		}
		if err != nil {
			// The foreign keys can't fail: the checks above ran with the pass and the event locked.
			return fmt.Errorf("add event %s to pass %s: %w", in.EventID, passID, err)
		}
		created = toPassEvent(row)
		return nil
	})
	if err != nil {
		return PassEvent{}, err
	}
	return created, nil
}

// List returns the events the pass covers, by their start time. An unknown pass is
// ErrPassNotFound.
func (s *PassEventService) List(ctx context.Context, passID uuid.UUID) ([]PassEvent, error) {
	// As in TicketTypeService.List: the pass is read first to tell "no events" from "no such pass".
	if _, err := s.queries.GetPass(ctx, passID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPassNotFound
	} else if err != nil {
		return nil, fmt.Errorf("get pass %s: %w", passID, err)
	}

	rows, err := s.queries.ListPassEvents(ctx, passID)
	if err != nil {
		return nil, fmt.Errorf("list events of pass %s: %w", passID, err)
	}
	events := make([]PassEvent, len(rows)) // [] in JSON when there are none, not null
	for i, row := range rows {
		events[i] = toPassEvent(row)
	}
	return events, nil
}

// Update changes the tier a covered event's ticket comes from and returns the row as stored.
// change gets the current tier id while the row is locked. It fails, storing nothing, with
// ErrPassNotFound, ErrPassSetupLocked, ErrPassEventNotFound, ErrVersionMismatch, an error from
// change, ErrEventCancelled, a *ValidationError (tier_id) or ErrTierNotSoldViaPasses.
func (s *PassEventService) Update(ctx context.Context, passID, eventID uuid.UUID, version int,
	change func(tierID *uuid.UUID) error) (PassEvent, error) {
	expected := toVersion(version)
	var updated PassEvent
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		pass, err := lockPassSetup(ctx, q, passID)
		if err != nil {
			return err
		}
		// The event before the row (see PassEventService). A covered event can't be deleted, so
		// an unknown one isn't covered.
		ev, err := q.GetEventForShare(ctx, eventID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassEventNotFound
		}
		if err != nil {
			return fmt.Errorf("lock event %s: %w", eventID, err)
		}
		row, err := q.GetPassEventForUpdate(ctx, eventdb.GetPassEventForUpdateParams{PassID: passID, EventID: eventID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassEventNotFound
		}
		if err != nil {
			return fmt.Errorf("lock event %s of pass %s: %w", eventID, passID, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}

		tierID := row.TierID
		if err := change(&tierID); err != nil {
			return err
		}
		if tierID == uuid.Nil() {
			return fieldError("tier_id", "is required")
		}
		if EventStatus(ev.Status) == EventCancelled {
			return ErrEventCancelled
		}
		tier, err := checkPassTier(ctx, q, pass, ev, tierID)
		if err != nil {
			return err
		}
		stored, err := q.UpdatePassEventTier(ctx, eventdb.UpdatePassEventTierParams{
			PassID: passID, EventID: eventID, Version: row.Version, TierID: tierID, TierSoldVia: tier.SoldVia,
		})
		if err != nil {
			return fmt.Errorf("change tier of event %s of pass %s: %w", eventID, passID, err)
		}
		updated = toPassEvent(stored)
		return nil
	})
	if err != nil {
		return PassEvent{}, err
	}
	return updated, nil
}

// Delete takes the event out of the pass. It fails with ErrPassNotFound, ErrPassSetupLocked,
// ErrPassEventNotFound or ErrVersionMismatch.
func (s *PassEventService) Delete(ctx context.Context, passID, eventID uuid.UUID, version int) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if _, err := lockPassSetup(ctx, q, passID); err != nil {
			return err
		}
		row, err := q.GetPassEventForUpdate(ctx, eventdb.GetPassEventForUpdateParams{PassID: passID, EventID: eventID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassEventNotFound
		}
		if err != nil {
			return fmt.Errorf("lock event %s of pass %s: %w", eventID, passID, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		if _, err := q.DeletePassEvent(ctx, eventdb.DeletePassEventParams{
			PassID: passID, EventID: eventID, Version: row.Version}); err != nil {
			return fmt.Errorf("take event %s out of pass %s: %w", eventID, passID, err)
		}
		return nil // exactly one row: it is locked and its version was just checked
	})
}

// checkPassEvent returns why the event can't be one of the pass's, or nil: it must be in the
// pass's series and currency (a *ValidationError on event_id), and not cancelled.
func checkPassEvent(pass eventdb.Pass, ev eventdb.Event) error {
	switch {
	case ev.SeriesID == nil || *ev.SeriesID != pass.SeriesID:
		return fieldError("event_id", "must be an event of the pass's series")
	case ev.Currency != pass.Currency:
		return fieldError("event_id", fmt.Sprintf("the event is sold in %s and the pass in %s: they must match", ev.Currency, pass.Currency))
	case EventStatus(ev.Status) == EventCancelled:
		return ErrEventCancelled
	}
	return nil
}

// checkPassTier reads the tier and returns it if it can be the pass's tier in the event: a tier of
// the event (else a *ValidationError on tier_id), of the pass's kind (likewise), sold through
// passes (else ErrTierNotSoldViaPasses). Call it with the event locked, so the tier stays as read.
func checkPassTier(ctx context.Context, q *eventdb.Queries, pass eventdb.Pass, ev eventdb.Event,
	tierID uuid.UUID) (eventdb.TicketTier, error) {
	tier, err := q.GetTier(ctx, tierID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tier.EventID != ev.ID {
		return eventdb.TicketTier{}, fieldError("tier_id", "no tier of this event has this id")
	}
	if err != nil {
		return eventdb.TicketTier{}, fmt.Errorf("get tier %s: %w", tierID, err)
	}
	if tier.Kind != pass.Kind {
		return eventdb.TicketTier{}, fieldError("tier_id", fmt.Sprintf("must be a %s tier, like the pass", pass.Kind))
	}
	if SoldVia(tier.SoldVia) == SoldViaSingle {
		return eventdb.TicketTier{}, ErrTierNotSoldViaPasses
	}
	return tier, nil
}

// checkPassLayout returns ErrPassLayoutMismatch if the pass keeps one seat for all its events
// (same_seat) and one of its other events is in another layout than ev. Layout copies (M1 step 11)
// will count as the same layout. The pass is locked, so no other event joins it meanwhile; keeping
// a covered event from moving to another layout is one of the rules of what passes block (M1 step
// 9b).
func checkPassLayout(ctx context.Context, q *eventdb.Queries, pass eventdb.Pass, ev eventdb.Event) error {
	if pass.SeatSelection == nil || PassSeatSelection(*pass.SeatSelection) != SameSeat {
		return nil
	}
	layouts, err := q.ListPassLayouts(ctx, eventdb.ListPassLayoutsParams{PassID: pass.ID, ExceptEventID: ev.ID})
	if err != nil {
		return fmt.Errorf("list layouts of pass %s: %w", pass.ID, err)
	}
	for _, layout := range layouts {
		if layout != ev.LayoutID {
			return ErrPassLayoutMismatch
		}
	}
	return nil
}

// fieldError is a *ValidationError with one problem.
func fieldError(field, message string) error {
	return &ValidationError{Fields: []FieldError{{Field: field, Message: message}}}
}
