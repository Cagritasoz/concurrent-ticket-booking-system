package event

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// TicketService gives tiers what they sell: seats to seated tiers and places in standing sections
// to standing tiers, creating, moving and removing an event's tickets in bulk. It is safe for
// concurrent use; one instance serves every request.
//
// Every change locks the event first (FOR UPDATE, through lockTicketSetup), like the tier, ticket
// type and price changes, so two admins can't give out the same seats, or a section's last
// places, at once, and the event can't be announced in the middle.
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
// this tier. A tier sold as whole sections is given whole sections only (SectionIDs), and a
// section it has can't be shared with another tier, even with move, unless that tier takes the
// whole section.
//
// It fails, changing nothing, with ErrTierNotFound, ErrTicketSetupLocked (the event is or was
// announced), ErrTierNotSeated, ErrLayoutNotActive or ErrLayoutArchived (the event's layout, or
// ErrHallArchived / ErrVenueArchived above it), a *ValidationError (nothing selected, ids that
// aren't seated sections or seats of the layout, or single seats for a tier sold as whole
// sections), a *TooManyTicketsError, a *SeatsInOtherTiersError or a *SplitSectionsError.
func (s *TicketService) AddSeats(ctx context.Context, tierID uuid.UUID, sel SeatSelection, move bool) (AddedSeats, error) {
	sel, err := sel.normalized()
	if err != nil {
		return AddedSeats{}, err
	}

	var added AddedSeats
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		// 1-2. The seated tier, and its event locked. A tier sold as whole sections takes no
		// single seats.
		ev, tier, err := lockTier(ctx, q, tierID, TierSeated)
		if err != nil {
			return err
		}
		if err := checkWholeSections(tier, sel); err != nil {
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

		// 8. No section sold whole is now shared with another tier: a seat tier taking a seat of a
		// table, even with move, would split it. Checked after writing, so it sees the result.
		return checkNoSplitSections(ctx, q, ev.ID, sel)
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
// draft event's seats are freed before the layout is changed. A tier sold as whole sections gives
// back whole sections only, so none of its sections is left with a free seat another tier could
// take.
//
// It fails, changing nothing, with ErrTierNotFound, ErrTicketSetupLocked, ErrTierNotSeated, a
// *ValidationError (nothing selected, ids that aren't seated sections or seats of the layout, or
// single seats for a tier sold as whole sections) or a *TooManyTicketsError.
func (s *TicketService) RemoveSeats(ctx context.Context, tierID uuid.UUID, sel SeatSelection) (int, error) {
	sel, err := sel.normalized()
	if err != nil {
		return 0, err
	}

	var removed int64
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		ev, tier, err := lockTier(ctx, q, tierID, TierSeated)
		if err != nil {
			return err
		}
		if err := checkWholeSections(tier, sel); err != nil {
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

// lockTier finds the tier, which must be of the kind, and locks its event (FOR UPDATE, through
// lockTicketSetup), returning the event and the tier as read under the lock: from then until the
// commit, nobody else changes the event's tickets, tiers or status. It fails with
// ErrTierNotFound, ErrTierNotSeated or ErrTierNotStanding (the tier is of the other kind), or
// ErrTicketSetupLocked.
func lockTier(ctx context.Context, q *eventdb.Queries, tierID uuid.UUID, kind TierKind) (eventdb.Event, eventdb.TicketTier, error) {
	// 1. The tier, read without a lock to learn its event and kind, which never change. A tier of
	// the other kind is refused here, without waiting for the event's lock.
	tier, err := q.GetTier(ctx, tierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Event{}, eventdb.TicketTier{}, ErrTierNotFound
	}
	if err != nil {
		return eventdb.Event{}, eventdb.TicketTier{}, fmt.Errorf("get tier %s: %w", tierID, err)
	}
	if TierKind(tier.Kind) != kind {
		if kind == TierSeated {
			return eventdb.Event{}, eventdb.TicketTier{}, ErrTierNotSeated
		}
		return eventdb.Event{}, eventdb.TicketTier{}, ErrTierNotStanding
	}

	// 2. Lock the event.
	ev, err := lockTicketSetup(ctx, q, tier.EventID)
	if errors.Is(err, ErrEventNotFound) {
		// The event was deleted after the read above, and the tier with it.
		return eventdb.Event{}, eventdb.TicketTier{}, ErrTierNotFound
	}
	if err != nil {
		return eventdb.Event{}, eventdb.TicketTier{}, err
	}
	// The tier may have been deleted while we waited for the lock (TierService.Delete locks the
	// event too), or its sold_as changed (TierService.Update, which also locks it). Read it again:
	// under the lock, it can't change or go away until the commit.
	tier, err = q.GetTier(ctx, tierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Event{}, eventdb.TicketTier{}, ErrTierNotFound
	}
	if err != nil {
		return eventdb.Event{}, eventdb.TicketTier{}, fmt.Errorf("get tier %s: %w", tierID, err)
	}
	return ev, tier, nil
}

// checkWholeSections returns a *ValidationError if the tier is sold as whole sections and the
// selection names single seats: such a tier is given, and gives back, whole sections only. Run it
// with the tier read under the event's lock, since its sold_as may change until then.
func checkWholeSections(tier eventdb.TicketTier, sel SeatSelection) error {
	if SoldAs(tier.SoldAs) == SoldAsSection && len(sel.SeatIDs) > 0 {
		return &ValidationError{Fields: []FieldError{{Field: "seat_ids",
			Message: "the tier is sold as whole sections: name its sections in section_ids, not single seats"}}}
	}
	return nil
}

// checkNoSplitSections returns a *SplitSectionsError if, after the change, a section among the
// selected ones (and those of the selected seats) has tickets in more than one tier while one of
// them is sold as whole sections. Run it after writing and before the commit, with the event
// locked: the error rolls the change back.
func checkNoSplitSections(ctx context.Context, q *eventdb.Queries, eventID uuid.UUID, sel SeatSelection) error {
	rows, err := q.ListSplitSections(ctx, eventdb.ListSplitSectionsParams{
		EventID: eventID, SectionIds: sel.SectionIDs, SeatIds: sel.SeatIDs, MaxRows: maxNamedConflicts,
	})
	if err != nil {
		return fmt.Errorf("check sections sold whole: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	split := &SplitSectionsError{Total: int(rows[0].Total)}
	for _, r := range rows {
		split.Sections = append(split.Sections, fmt.Sprintf("%s (%s)", r.SectionName, strings.Join(r.TierNames, ", ")))
	}
	return split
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

// SetPlaces sets how many places of the standing section the standing tier has: it creates
// tickets for the places added, or deletes them for the places taken away, and returns the new
// number with what that created or deleted. Setting the number the tier already has changes
// nothing, and 0 takes all its places in the section away. The places of all the event's tiers
// in the section must fit its capacity, and a section with places of a tier sold as whole
// sections (a standing box) has places of that tier only.
//
// Raising the number needs the layout active (a draft's capacities may still change); lowering
// it doesn't, as for removing seats.
//
// It fails, changing nothing, with ErrTierNotFound, ErrTierNotStanding, ErrTicketSetupLocked,
// ErrSectionNotFound (unknown, or not of the event's layout), ErrSectionNotStanding,
// ErrLayoutNotActive or ErrLayoutArchived (or ErrHallArchived / ErrVenueArchived above it), a
// *ValidationError (places missing or negative), a *TooManyPlacesError, an *OverCapacityError or
// a *SplitSectionsError.
func (s *TicketService) SetPlaces(ctx context.Context, tierID, sectionID uuid.UUID, places *int) (PlacesChange, error) {
	switch {
	case places == nil:
		return PlacesChange{}, &ValidationError{Fields: []FieldError{{Field: "places", Message: "is required"}}}
	case *places < 0:
		return PlacesChange{}, &ValidationError{Fields: []FieldError{{Field: "places", Message: "must be 0 or more"}}}
	}
	want := *places

	change := PlacesChange{Places: want}
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		// 1-2. The standing tier, and its event locked: no tier's places change until the commit.
		ev, _, err := lockTier(ctx, q, tierID, TierStanding)
		if err != nil {
			return err
		}

		// 3. A standing section of the event's layout. Its layout and kind never change.
		section, err := q.GetSection(ctx, sectionID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && section.LayoutID != ev.LayoutID {
			return ErrSectionNotFound
		}
		if err != nil {
			return fmt.Errorf("get section %s: %w", sectionID, err)
		}
		if SectionKind(section.Kind) != SectionStanding {
			return ErrSectionNotStanding
		}

		// 4. What the tier has there now.
		has, err := q.CountTierPlaces(ctx, eventdb.CountTierPlacesParams{SectionID: sectionID, TierID: tierID})
		if err != nil {
			return fmt.Errorf("count the tier's places: %w", err)
		}
		current := int(has)

		switch {
		case want > current:
			// 5. Raising: the layout active and locked FOR SHARE, so the section's capacity can't
			// change until the commit. It is read again under that lock: the read above may be
			// older than a change committed before the layout was activated.
			if _, err := lockActiveLayout(ctx, q, ev.LayoutID); err != nil {
				return err
			}
			section, err = q.GetSection(ctx, sectionID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSectionNotFound
			}
			if err != nil {
				return fmt.Errorf("get section %s: %w", sectionID, err)
			}
			all, err := q.CountSectionPlaces(ctx, eventdb.CountSectionPlacesParams{SectionID: sectionID, EventID: ev.ID})
			if err != nil {
				return fmt.Errorf("count the section's places: %w", err)
			}
			taken := int(all) - current // by the other tiers
			// want > capacity-taken rather than taken+want > capacity: a huge want can't overflow.
			if capacity := int(*section.Capacity); want > capacity-taken {
				return &OverCapacityError{Section: section.Name, Capacity: capacity, Taken: taken}
			}
			if want-current > MaxTicketsPerRequest {
				return &TooManyPlacesError{Places: want - current}
			}
			created, err := q.CreateStandingTickets(ctx, eventdb.CreateStandingTicketsParams{
				EventID: ev.ID, TierID: tierID, SectionID: sectionID, Places: int32(want - current),
			})
			if err != nil {
				return fmt.Errorf("create places in tier %s: %w", tierID, err)
			}
			change.Created = int(created)

			// 6. A standing section sold whole (a box for 10) has places of that one tier only.
			// Lowering never splits a section, so only raising checks.
			if err := checkNoSplitSections(ctx, q, ev.ID, SeatSelection{
				SectionIDs: []uuid.UUID{sectionID}, SeatIDs: []uuid.UUID{},
			}); err != nil {
				return err
			}

		case want < current:
			// 5. Lowering: the newest places go.
			if current-want > MaxTicketsPerRequest {
				return &TooManyPlacesError{Places: current - want}
			}
			deleted, err := q.DeleteStandingTickets(ctx, eventdb.DeleteStandingTicketsParams{
				SectionID: sectionID, TierID: tierID, Places: int32(current - want),
			})
			if err != nil {
				return fmt.Errorf("delete places of tier %s: %w", tierID, err)
			}
			change.Deleted = int(deleted)
		}
		return nil
	})
	if err != nil {
		return PlacesChange{}, err
	}
	return change, nil
}

// ListPlaces returns the standing tier's places, by section in the layout's order, with each
// section's capacity; an empty slice when it has none. It fails with ErrTierNotFound or
// ErrTierNotStanding.
func (s *TicketService) ListPlaces(ctx context.Context, tierID uuid.UUID) ([]TierPlaces, error) {
	tier, err := s.queries.GetTier(ctx, tierID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTierNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get tier %s: %w", tierID, err)
	}
	if TierKind(tier.Kind) != TierStanding {
		return nil, ErrTierNotStanding
	}
	// Two reads without a transaction: a tier deleted between them gives an empty list, which
	// was the truth a moment before. A read needs no lock.
	rows, err := s.queries.ListTierPlaces(ctx, tierID)
	if err != nil {
		return nil, fmt.Errorf("list places of tier %s: %w", tierID, err)
	}
	places := make([]TierPlaces, len(rows))
	for i, r := range rows {
		places[i] = TierPlaces{SectionID: r.SectionID, SectionName: r.SectionName, Capacity: int(r.Capacity), Places: int(r.Places)}
	}
	return places, nil
}
