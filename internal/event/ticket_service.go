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

// TicketService gives tiers what they sell: it creates, moves and removes an event's tickets in
// bulk. It is safe for concurrent use; one instance serves every request.
//
// Every change locks the event first (FOR UPDATE, through lockTicketSetup), like the tier, ticket
// type and price changes, so two admins can't give out the same seats at once, and the event
// can't be announced in the middle.
type TicketService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewTicketService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewTicketService(pool *pgxpool.Pool) *TicketService {
	return &TicketService{pool: pool, queries: eventdb.New(pool)}
}

// AddSeats puts the selected seats of the event's layout in the seated tier: one ticket per seat
// that has none yet. A seat already in this tier is left as it is, so a repeated request changes
// nothing. A seat in another tier is a conflict, unless move is true: then its ticket moves to
// this tier.
//
// It fails, changing nothing, with ErrTierNotFound, ErrTicketSetupLocked (the event is or was
// announced), ErrTierNotSeated, ErrLayoutNotActive or ErrLayoutArchived (the event's layout, or
// ErrHallArchived / ErrVenueArchived above it), a *ValidationError (nothing selected, or ids
// that aren't seated sections or seats of the layout), a *TooManyTicketsError or a
// *SeatsInOtherTiersError.
func (s *TicketService) AddSeats(ctx context.Context, tierID uuid.UUID, sel SeatSelection, move bool) (AddedSeats, error) {
	sel, err := sel.normalized()
	if err != nil {
		return AddedSeats{}, err
	}

	var added AddedSeats
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		// 1-2. The seated tier, and its event locked.
		ev, err := lockSeatedTier(ctx, q, tierID)
		if err != nil {
			return err
		}

		// 3. The layout must be active (an active layout's seats no longer change), with its hall
		// and venue not archived. They are locked FOR SHARE, so it stays active until the commit.
		if _, err := lockActiveLayout(ctx, q, ev.LayoutID); err != nil {
			return err
		}

		// 4-5. Every id is a seated section, or a seat, of this layout, and not too many seats.
		if err := checkSelection(ctx, q, ev.LayoutID, sel); err != nil {
			return err
		}

		// 6. Seats already in another tier: a conflict, or moved here when the request says so.
		if move {
			moved, err := q.MoveSeatedTickets(ctx, eventdb.MoveSeatedTicketsParams{
				EventID: ev.ID, TierID: tierID, SectionIds: sel.SectionIDs, SeatIds: sel.SeatIDs,
			})
			if err != nil {
				return fmt.Errorf("move tickets to tier %s: %w", tierID, err)
			}
			added.Moved = int(moved)
		} else if err := checkNoOtherTiers(ctx, q, ev.ID, tierID, sel); err != nil {
			return err
		}

		// 7. One ticket per selected seat that has none yet.
		created, err := q.CreateSeatedTickets(ctx, eventdb.CreateSeatedTicketsParams{
			EventID: ev.ID, TierID: tierID, LayoutID: ev.LayoutID, SectionIds: sel.SectionIDs, SeatIds: sel.SeatIDs,
		})
		if err != nil {
			return fmt.Errorf("create tickets in tier %s: %w", tierID, err)
		}
		added.Created = int(created)
		return nil
	})
	if err != nil {
		return AddedSeats{}, err
	}
	return added, nil
}

// RemoveSeats takes the selected seats out of the seated tier: it deletes their tickets of this
// tier and returns how many. Selected seats in another tier, or in none, are left alone, so a
// repeated request removes nothing. Before the event is announced nothing is sold, so any ticket
// can go; after it, taking seats out of sale kills their tickets instead (M1 step 11).
//
// The layout doesn't need to be active: removing tickets only takes seats away, and it is how a
// draft event's seats are freed before the layout is changed.
//
// It fails, changing nothing, with ErrTierNotFound, ErrTicketSetupLocked, ErrTierNotSeated, a
// *ValidationError (nothing selected, or ids that aren't seated sections or seats of the layout)
// or a *TooManyTicketsError.
func (s *TicketService) RemoveSeats(ctx context.Context, tierID uuid.UUID, sel SeatSelection) (int, error) {
	sel, err := sel.normalized()
	if err != nil {
		return 0, err
	}

	var removed int64
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		ev, err := lockSeatedTier(ctx, q, tierID)
		if err != nil {
			return err
		}
		if err := checkSelection(ctx, q, ev.LayoutID, sel); err != nil {
			return err
		}
		removed, err = q.DeleteSeatedTickets(ctx, eventdb.DeleteSeatedTicketsParams{
			EventID: ev.ID, TierID: tierID, SectionIds: sel.SectionIDs, SeatIds: sel.SeatIDs,
		})
		if err != nil {
			return fmt.Errorf("delete tickets of tier %s: %w", tierID, err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int(removed), nil
}

// normalized returns the selection with nil lists made empty (nil would reach Postgres as NULL
// rather than an empty array; empty is clearer), or a *ValidationError if it names nothing.
func (sel SeatSelection) normalized() (SeatSelection, error) {
	if sel.SectionIDs == nil {
		sel.SectionIDs = []uuid.UUID{}
	}
	if sel.SeatIDs == nil {
		sel.SeatIDs = []uuid.UUID{}
	}
	if len(sel.SectionIDs) == 0 && len(sel.SeatIDs) == 0 {
		return SeatSelection{}, &ValidationError{Fields: []FieldError{
			{Field: "section_ids", Message: "name at least one section or seat (section_ids or seat_ids)"}}}
	}
	return sel, nil
}

// lockSeatedTier finds the seated tier and locks its event (FOR UPDATE, through lockTicketSetup),
// returning the event: from then until the commit, nobody else changes the event's tickets, tiers
// or status. It fails with ErrTierNotFound, ErrTierNotSeated or ErrTicketSetupLocked.
func lockSeatedTier(ctx context.Context, q *eventdb.Queries, tierID uuid.UUID) (eventdb.Event, error) {
	// 1. The tier, read without a lock to learn its event and kind, which never change. A
	// standing tier is refused here, without waiting for the event's lock.
	tier, err := q.GetTier(ctx, tierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Event{}, ErrTierNotFound
	}
	if err != nil {
		return eventdb.Event{}, fmt.Errorf("get tier %s: %w", tierID, err)
	}
	if TierKind(tier.Kind) != TierSeated {
		return eventdb.Event{}, ErrTierNotSeated
	}

	// 2. Lock the event.
	ev, err := lockTicketSetup(ctx, q, tier.EventID)
	if errors.Is(err, ErrEventNotFound) {
		return eventdb.Event{}, ErrTierNotFound // the event was deleted after the read above, and the tier with it
	}
	if err != nil {
		return eventdb.Event{}, err
	}
	// The tier may have been deleted while we waited for the lock (TierService.Delete locks the
	// event too). Read it again: under the lock, it can't go away until the commit.
	if _, err := q.GetTier(ctx, tierID); errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Event{}, ErrTierNotFound
	} else if err != nil {
		return eventdb.Event{}, fmt.Errorf("get tier %s: %w", tierID, err)
	}
	return ev, nil
}

// checkSelection returns a *ValidationError naming the selected ids that aren't seated sections,
// or seats, of the layout (unknown, of another layout, or a standing section), on both fields at
// once, or a *TooManyTicketsError if it names more than MaxTicketsPerRequest seats.
func checkSelection(ctx context.Context, q *eventdb.Queries, layoutID uuid.UUID, sel SeatSelection) error {
	badSections, err := q.ListInvalidSeatedSections(ctx, eventdb.ListInvalidSeatedSectionsParams{
		LayoutID: layoutID, SectionIds: sel.SectionIDs,
	})
	if err != nil {
		return fmt.Errorf("check selected sections: %w", err)
	}
	badSeats, err := q.ListInvalidSeats(ctx, eventdb.ListInvalidSeatsParams{LayoutID: layoutID, SeatIds: sel.SeatIDs})
	if err != nil {
		return fmt.Errorf("check selected seats: %w", err)
	}

	var problems fieldErrors
	if len(badSections) > 0 {
		problems.add("section_ids", idsProblem("not seated sections of the event's layout", badSections))
	}
	if len(badSeats) > 0 {
		problems.add("seat_ids", idsProblem("not seats of the event's layout", badSeats))
	}
	if len(problems) > 0 {
		return &ValidationError{Fields: problems}
	}

	count, err := q.CountSelectedSeats(ctx, eventdb.CountSelectedSeatsParams{
		SectionIds: sel.SectionIDs, SeatIds: sel.SeatIDs,
	})
	if err != nil {
		return fmt.Errorf("count selected seats: %w", err)
	}
	if count > MaxTicketsPerRequest {
		return &TooManyTicketsError{Seats: int(count)}
	}
	return nil
}

// checkNoOtherTiers returns a *SeatsInOtherTiersError if any selected seat already has a ticket
// of the event in another tier, naming the first of them.
func checkNoOtherTiers(ctx context.Context, q *eventdb.Queries, eventID, tierID uuid.UUID, sel SeatSelection) error {
	rows, err := q.ListSelectedSeatsInOtherTiers(ctx, eventdb.ListSelectedSeatsInOtherTiersParams{
		EventID: eventID, TierID: tierID, SectionIds: sel.SectionIDs, SeatIds: sel.SeatIDs,
		MaxRows: maxNamedConflicts,
	})
	if err != nil {
		return fmt.Errorf("check seats in other tiers: %w", err)
	}
	if len(rows) == 0 {
		return nil
	} // No conflict
	conflict := &SeatsInOtherTiersError{Total: int(rows[0].Total)}
	for _, r := range rows {
		conflict.Seats = append(conflict.Seats, fmt.Sprintf("%s %s-%s (%s)", r.SectionName, r.RowLabel, r.SeatLabel, r.TierName))
	}
	return conflict
}
