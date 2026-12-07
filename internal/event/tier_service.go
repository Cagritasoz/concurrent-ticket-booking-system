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

// TierService holds the rules for ticket tiers, like SectionService for sections. It is safe for
// concurrent use; one instance serves every request.
//
// Tiers change until their event is announced. Every change (Create, Update, Delete) locks the
// event first (FOR UPDATE, invariant I14) and then the tier, the parent before the child as
// everywhere, so the event can't be announced, nor its tickets change, before the commit. The
// venue tree isn't locked: a tier names no layout or section, its tickets do.
type TierService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewTierService creates the service on a connection pool. cmd/ticketing calls it once at startup.
func NewTierService(pool *pgxpool.Pool) *TierService {
	return &TierService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the tier with this id, or ErrTierNotFound.
func (s *TierService) Get(ctx context.Context, id uuid.UUID) (Tier, error) {
	row, err := s.queries.GetTier(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tier{}, ErrTierNotFound
	}
	if err != nil {
		return Tier{}, fmt.Errorf("get tier %s: %w", id, err)
	}
	return toTier(row), nil
}

// Create checks the input and stores it as a new, empty tier of the event. It fails, storing
// nothing, with a *ValidationError, ErrEventNotFound, ErrTicketSetupLocked (the event is or was
// announced) or ErrTierNameTaken.
func (s *TierService) Create(ctx context.Context, eventID uuid.UUID, in TierInput) (Tier, error) {
	in, err := in.clean(nil)
	if err != nil {
		return Tier{}, err
	}

	var created Tier
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if _, err := lockTicketSetup(ctx, q, eventID); err != nil {
			return err
		}
		row, err := q.CreateTier(ctx, eventdb.CreateTierParams{
			EventID: eventID, Name: in.Name, Description: in.Description, Kind: string(in.Kind),
			PerCustomerLimit: in.limit(), SoldAs: string(in.SoldAs), SoldVia: string(in.SoldVia),
		})
		if postgres.IsUniqueViolation(err, "ticket_tiers_event_id_name_key") {
			return ErrTierNameTaken // the unique index is the real check, as for halls
		}
		if err != nil {
			return fmt.Errorf("create tier of event %s: %w", eventID, err)
		}
		created = toTier(row)
		return nil
	})
	if err != nil {
		return Tier{}, err
	}
	return created, nil
}

// List returns every tier of the event, whatever the event's status, in the order they were
// created. There is no paging: an event has only a few tiers. An unknown event is
// ErrEventNotFound.
func (s *TierService) List(ctx context.Context, eventID uuid.UUID) ([]Tier, error) {
	// As in HallService.List: the event is read first to tell "no tiers" from "no such event".
	if _, err := s.queries.GetEvent(ctx, eventID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrEventNotFound
	} else if err != nil {
		return nil, fmt.Errorf("get event %s: %w", eventID, err)
	}

	rows, err := s.queries.ListTiers(ctx, eventID)
	if err != nil {
		return nil, fmt.Errorf("list tiers of event %s: %w", eventID, err)
	}
	tiers := make([]Tier, len(rows)) // [] in JSON when there are none, not null
	for i, row := range rows {
		tiers[i] = toTier(row)
	}
	return tiers, nil
}

// Update changes the tier with this id and returns it as stored, like SectionService.Update:
// change gets the tier's current values while the row is locked, and the result is checked with
// the rules of Create, plus that the kind stays as it is. It fails, storing nothing, with
// ErrTierNotFound, ErrTicketSetupLocked, ErrVersionMismatch, an error from change, a
// *ValidationError, ErrTierHasTickets (SoldAs changes while the tier has tickets), ErrTierHasPrices
// (SoldVia becomes pass_only while the tier has prices), ErrTierUsedByPass (SoldVia becomes single
// while a pass uses the tier) or ErrTierNameTaken.
func (s *TierService) Update(ctx context.Context, id uuid.UUID, version int, change func(in *TierInput) error) (Tier, error) {
	var updated Tier
	err := s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.TicketTier) error {
		current := toTier(row)
		in := current.input()
		if err := change(&in); err != nil {
			return err
		}
		in, err := in.clean(&current.Kind)
		if err != nil {
			return err
		}
		if in.SoldAs != current.SoldAs {
			// The event is locked, so no ticket can be created between this check and the commit.
			hasTickets, err := q.TierHasTickets(ctx, id)
			if err != nil {
				return fmt.Errorf("check tickets of tier %s: %w", id, err)
			}
			if hasTickets {
				return ErrTierHasTickets
			}
		}
		if in.SoldVia == SoldViaPassOnly && current.SoldVia != SoldViaPassOnly {
			// A pass_only tier's own prices would never be charged. The event is locked, and a
			// price is only created with it locked, so none can be added before the commit.
			hasPrices, err := q.TierHasPrices(ctx, id)
			if err != nil {
				return fmt.Errorf("check prices of tier %s: %w", id, err)
			}
			if hasPrices {
				return ErrTierHasPrices
			}
		}
		stored, err := q.UpdateTier(ctx, eventdb.UpdateTierParams{
			ID: id, Version: row.Version, Name: in.Name, Description: in.Description,
			PerCustomerLimit: in.limit(), SoldAs: string(in.SoldAs), SoldVia: string(in.SoldVia),
		})
		if postgres.IsUniqueViolation(err, "ticket_tiers_event_id_name_key") {
			return ErrTierNameTaken
		}
		if postgres.IsCheckViolation(err, "pass_events_tier_sold_via_check") {
			// single cascaded to a pass's pass_events row, which takes only tiers sold through
			// passes: the database is the check, so a pass added meanwhile is seen too.
			return ErrTierUsedByPass
		}
		if err != nil {
			return fmt.Errorf("update tier %s: %w", id, err)
		}
		updated = toTier(stored)
		return nil
	})
	if err != nil {
		return Tier{}, err
	}
	return updated, nil
}

// Delete removes the tier with this id, its tickets (first: they have no ON DELETE) and its
// prices. It fails with ErrTierNotFound, ErrTicketSetupLocked or ErrVersionMismatch.
func (s *TierService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	return s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.TicketTier) error {
		// The event is locked (see change), so no ticket can be added between the two deletes.
		if _, err := q.DeleteTierTickets(ctx, id); err != nil {
			return fmt.Errorf("delete tickets of tier %s: %w", id, err)
		}
		// pass_events_tier_id_fkey has no ON DELETE: a tier a pass takes tickets from stays. A pass
		// only gains a tier with the event locked, and the event is locked here, so the key's answer
		// is the current one.
		_, err := q.DeleteTier(ctx, eventdb.DeleteTierParams{ID: id, Version: row.Version})
		if postgres.IsForeignKeyViolation(err, "pass_events_tier_id_fkey") {
			return ErrTierInPass
		}
		if err != nil {
			return fmt.Errorf("delete tier %s: %w", id, err)
		}
		return nil // exactly one row: the tier is locked and its version was just checked
	})
}

// change runs the checks Update and Delete share, in one transaction, and then fn. In order:
//
//  1. Read the tier without a lock, only to learn its event, which never changes.
//  2. Lock the event and check it isn't announced. As for an archived parent (see
//     HallService.change), that comes before the version: reading the tier again wouldn't help.
//  3. Lock the tier and read it again: it may have changed before the lock.
//  4. Check the version.
func (s *TierService) change(ctx context.Context, id uuid.UUID, version int,
	fn func(q *eventdb.Queries, row eventdb.TicketTier) error) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetTier(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTierNotFound
		}
		if err != nil {
			return fmt.Errorf("get tier %s: %w", id, err)
		}
		if _, err := lockTicketSetup(ctx, q, row.EventID); errors.Is(err, ErrEventNotFound) {
			return ErrTierNotFound // the event was deleted after the read above, and the tier with it
		} else if err != nil {
			return err
		}

		row, err = q.GetTierForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTierNotFound // deleted between the first read and the lock
		}
		if err != nil {
			return fmt.Errorf("lock tier %s: %w", id, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		return fn(q, row)
	})
}

// lockTicketSetup is how a change to what an event sells (a tier, ticket type, price or ticket)
// starts, in the transaction of q: it locks the event (FOR UPDATE), checks it isn't announced and
// returns it. It fails with ErrEventNotFound or ErrTicketSetupLocked (announced, or cancelled,
// which an event only is after announcing).
func lockTicketSetup(ctx context.Context, q *eventdb.Queries, eventID uuid.UUID) (eventdb.Event, error) {
	row, err := q.GetEventForUpdate(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Event{}, ErrEventNotFound
	}
	if err != nil {
		return eventdb.Event{}, fmt.Errorf("lock event %s: %w", eventID, err)
	}
	switch EventStatus(row.Status) {
	case EventDraft, EventSubmitted, EventConfirmed:
		return row, nil
	default:
		return eventdb.Event{}, ErrTicketSetupLocked
	}
}
