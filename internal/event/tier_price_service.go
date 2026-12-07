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

// TierPriceService holds the rules for prices, like TierService for tiers. It is safe for
// concurrent use; one instance serves every request.
//
// Prices change until their event is announced, one at a time, each with its version. Every
// change locks the event first (FOR UPDATE, through lockTicketSetup) and then the price. Tiers and
// ticket types lock the same event before they are deleted, so neither can disappear while a
// price is created for it.
type TierPriceService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewTierPriceService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewTierPriceService(pool *pgxpool.Pool) *TierPriceService {
	return &TierPriceService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the price of the ticket type in the tier, or ErrTierPriceNotFound.
func (s *TierPriceService) Get(ctx context.Context, tierID, ticketTypeID uuid.UUID) (TierPrice, error) {
	row, err := s.queries.GetTierPrice(ctx, eventdb.GetTierPriceParams{TierID: tierID, TicketTypeID: ticketTypeID})
	if errors.Is(err, pgx.ErrNoRows) {
		return TierPrice{}, ErrTierPriceNotFound
	}
	if err != nil {
		return TierPrice{}, fmt.Errorf("get price of ticket type %s in tier %s: %w", ticketTypeID, tierID, err)
	}
	return toTierPrice(row), nil
}

// Create stores the price of a ticket type in the tier. It fails, storing nothing, with a
// *ValidationError (the amount, or a ticket_type_id that names no type of the tier's event),
// ErrTierNotFound, ErrTicketSetupLocked, ErrTierPassOnly (the tier is sold only through passes,
// whose own price applies) or ErrTierPriceExists.
func (s *TierPriceService) Create(ctx context.Context, tierID uuid.UUID, in TierPriceInput) (TierPrice, error) {
	if err := validAmount(in.Amount); err != nil {
		return TierPrice{}, err
	}

	var created TierPrice
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		// The tier is read first only to learn its event, which never changes.
		tier, err := q.GetTier(ctx, tierID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTierNotFound
		}
		if err != nil {
			return fmt.Errorf("get tier %s: %w", tierID, err)
		}
		if _, err := lockTicketSetup(ctx, q, tier.EventID); errors.Is(err, ErrEventNotFound) {
			return ErrTierNotFound // the event was deleted after the read above, and the tier with it
		} else if err != nil {
			return err
		}
		// Then again under the event's lock: its sold_via may have changed while we waited
		// (TierService.Update locks the event too), and a pass_only tier has no prices.
		tier, err = q.GetTier(ctx, tierID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTierNotFound
		}
		if err != nil {
			return fmt.Errorf("get tier %s: %w", tierID, err)
		}
		if SoldVia(tier.SoldVia) == SoldViaPassOnly {
			return ErrTierPassOnly
		}

		row, err := q.CreateTierPrice(ctx, eventdb.CreateTierPriceParams{
			TierID: tierID, TicketTypeID: in.TicketTypeID, EventID: tier.EventID, PriceAmount: *in.Amount,
		})
		switch {
		case postgres.IsUniqueViolation(err, "tier_prices_pkey"):
			return ErrTierPriceExists
		case postgres.IsForeignKeyViolation(err, "tier_prices_ticket_type_id_fkey"):
			return unknownTicketType() // none has the id, or it is another event's
		case postgres.IsForeignKeyViolation(err, "tier_prices_tier_id_fkey"):
			return ErrTierNotFound // deleted between the read above and the event's lock
		case err != nil:
			return fmt.Errorf("create price of ticket type %s in tier %s: %w", in.TicketTypeID, tierID, err)
		}
		created = toTierPrice(row)
		return nil
	})
	if err != nil {
		return TierPrice{}, err
	}
	return created, nil
}

// List returns every price of the event, row by row of the price matrix: by tier and then by
// ticket type, each in the order they were created. An unknown event is ErrEventNotFound.
func (s *TierPriceService) List(ctx context.Context, eventID uuid.UUID) ([]TierPrice, error) {
	// As in TierService.List: the event is read first to tell "no prices" from "no such event".
	if _, err := s.queries.GetEvent(ctx, eventID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrEventNotFound
	} else if err != nil {
		return nil, fmt.Errorf("get event %s: %w", eventID, err)
	}

	rows, err := s.queries.ListEventTierPrices(ctx, eventID)
	if err != nil {
		return nil, fmt.Errorf("list prices of event %s: %w", eventID, err)
	}
	prices := make([]TierPrice, len(rows)) // [] in JSON when there are none, not null
	for i, row := range rows {
		prices[i] = toTierPrice(row)
	}
	return prices, nil
}

// Update changes the amount of a price and returns it as stored: change gets the current amount
// while the row is locked, like TierService.Update, and may set it to nil, which is refused as
// missing (a PATCH with "amount": null). It fails, storing nothing, with ErrTierPriceNotFound,
// ErrTicketSetupLocked, ErrVersionMismatch, an error from change or a *ValidationError.
func (s *TierPriceService) Update(ctx context.Context, tierID, ticketTypeID uuid.UUID, version int,
	change func(amount **int64) error) (TierPrice, error) {
	var updated TierPrice
	err := s.change(ctx, tierID, ticketTypeID, version, func(q *eventdb.Queries, row eventdb.TierPrice) error {
		amount := new(row.PriceAmount)
		if err := change(&amount); err != nil {
			return err
		}
		if err := validAmount(amount); err != nil {
			return err
		}
		stored, err := q.UpdateTierPrice(ctx, eventdb.UpdateTierPriceParams{
			TierID: tierID, TicketTypeID: ticketTypeID, Version: row.Version, PriceAmount: *amount,
		})
		if err != nil {
			return fmt.Errorf("update price of ticket type %s in tier %s: %w", ticketTypeID, tierID, err)
		}
		updated = toTierPrice(stored)
		return nil
	})
	if err != nil {
		return TierPrice{}, err
	}
	return updated, nil
}

// Delete removes the price: the ticket type is then no longer sold in the tier. It fails with
// ErrTierPriceNotFound, ErrTicketSetupLocked or ErrVersionMismatch.
func (s *TierPriceService) Delete(ctx context.Context, tierID, ticketTypeID uuid.UUID, version int) error {
	return s.change(ctx, tierID, ticketTypeID, version, func(q *eventdb.Queries, row eventdb.TierPrice) error {
		if _, err := q.DeleteTierPrice(ctx, eventdb.DeleteTierPriceParams{
			TierID: tierID, TicketTypeID: ticketTypeID, Version: row.Version,
		}); err != nil {
			return fmt.Errorf("delete price of ticket type %s in tier %s: %w", ticketTypeID, tierID, err)
		}
		return nil // exactly one row: the price is locked and its version was just checked
	})
}

// change runs the checks Update and Delete share, in one transaction, and then fn, in the order
// of TierService.change: read the price to learn its event, lock the event and check it isn't
// announced, lock the price and read it again, check the version.
func (s *TierPriceService) change(ctx context.Context, tierID, ticketTypeID uuid.UUID, version int,
	fn func(q *eventdb.Queries, row eventdb.TierPrice) error) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetTierPrice(ctx, eventdb.GetTierPriceParams{TierID: tierID, TicketTypeID: ticketTypeID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTierPriceNotFound
		}
		if err != nil {
			return fmt.Errorf("get price of ticket type %s in tier %s: %w", ticketTypeID, tierID, err)
		}
		if _, err := lockTicketSetup(ctx, q, row.EventID); errors.Is(err, ErrEventNotFound) {
			return ErrTierPriceNotFound // the event was deleted after the read above, and the price with it
		} else if err != nil {
			return err
		}

		row, err = q.GetTierPriceForUpdate(ctx, eventdb.GetTierPriceForUpdateParams{TierID: tierID, TicketTypeID: ticketTypeID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTierPriceNotFound // deleted between the first read and the lock
		}
		if err != nil {
			return fmt.Errorf("lock price of ticket type %s in tier %s: %w", ticketTypeID, tierID, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		return fn(q, row)
	})
}
