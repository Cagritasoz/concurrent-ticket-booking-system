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

// PassPriceService holds the rules for a pass's price options, like TicketTypeService for an
// event's ticket types. It is safe for concurrent use; one instance serves every request.
//
// Price options change while their pass is a draft. Every change (Create, Update, Delete) locks the
// pass first (FOR UPDATE, through lockPassSetup) and then the option, the parent before the child,
// so the pass can't be announced before the commit.
type PassPriceService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewPassPriceService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewPassPriceService(pool *pgxpool.Pool) *PassPriceService {
	return &PassPriceService{pool: pool, queries: eventdb.New(pool)}
}

// lockPassSetup locks the pass (FOR UPDATE) until the transaction ends and returns it, or
// ErrPassNotFound, or ErrPassSetupLocked if it isn't a draft, like lockTicketSetup for an event.
// Announcing a pass (M1 step 10) will lock it the same way, so a change that passed this check
// commits before the pass is announced.
func lockPassSetup(ctx context.Context, q *eventdb.Queries, passID uuid.UUID) (eventdb.Pass, error) {
	row, err := q.GetPassForUpdate(ctx, passID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Pass{}, ErrPassNotFound
	}
	if err != nil {
		return eventdb.Pass{}, fmt.Errorf("lock pass %s: %w", passID, err)
	}
	if PassStatus(row.Status) != PassDraft {
		return eventdb.Pass{}, ErrPassSetupLocked
	}
	return row, nil
}

// Get returns the price option with this id, or ErrPassPriceNotFound.
func (s *PassPriceService) Get(ctx context.Context, id uuid.UUID) (PassPrice, error) {
	row, err := s.queries.GetPassPrice(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return PassPrice{}, ErrPassPriceNotFound
	}
	if err != nil {
		return PassPrice{}, fmt.Errorf("get pass price %s: %w", id, err)
	}
	return toPassPrice(row), nil
}

// Create checks the input and stores it as a new price option of the pass. It fails, storing
// nothing, with a *ValidationError, ErrPassNotFound, ErrPassSetupLocked or ErrPassPriceNameTaken.
func (s *PassPriceService) Create(ctx context.Context, passID uuid.UUID, in PassPriceInput) (PassPrice, error) {
	in, err := in.clean()
	if err != nil {
		return PassPrice{}, err
	}

	var created PassPrice
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if _, err := lockPassSetup(ctx, q, passID); err != nil {
			return err
		}
		row, err := q.CreatePassPrice(ctx, eventdb.CreatePassPriceParams{
			PassID: passID, Name: in.Name, Description: in.Description, PriceAmount: *in.Amount,
			Visibility: string(in.Visibility),
		})
		if postgres.IsUniqueViolation(err, "pass_prices_pass_id_name_key") {
			return ErrPassPriceNameTaken // the unique index is the real check, as for ticket types
		}
		if err != nil {
			return fmt.Errorf("create price of pass %s: %w", passID, err)
		}
		created = toPassPrice(row)
		return nil
	})
	if err != nil {
		return PassPrice{}, err
	}
	return created, nil
}

// List returns every price option of the pass, admin-only ones included, in the order they were
// created. There is no paging: a pass has only a few options. An unknown pass is ErrPassNotFound.
func (s *PassPriceService) List(ctx context.Context, passID uuid.UUID) ([]PassPrice, error) {
	// As in TicketTypeService.List: the pass is read first to tell "no options" from "no such pass".
	if _, err := s.queries.GetPass(ctx, passID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPassNotFound
	} else if err != nil {
		return nil, fmt.Errorf("get pass %s: %w", passID, err)
	}

	rows, err := s.queries.ListPassPrices(ctx, passID)
	if err != nil {
		return nil, fmt.Errorf("list prices of pass %s: %w", passID, err)
	}
	prices := make([]PassPrice, len(rows)) // [] in JSON when there are none, not null
	for i, row := range rows {
		prices[i] = toPassPrice(row)
	}
	return prices, nil
}

// Update changes the price option with this id and returns it as stored, like
// TicketTypeService.Update: change gets the option's current values while the row is locked, and
// the result is checked with the rules of Create. It fails, storing nothing, with
// ErrPassPriceNotFound, ErrPassSetupLocked, ErrVersionMismatch, an error from change, a
// *ValidationError or ErrPassPriceNameTaken.
func (s *PassPriceService) Update(ctx context.Context, id uuid.UUID, version int,
	change func(in *PassPriceInput) error) (PassPrice, error) {
	var updated PassPrice
	err := s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.PassPrice) error {
		in := toPassPrice(row).input()
		if err := change(&in); err != nil {
			return err
		}
		in, err := in.clean()
		if err != nil {
			return err
		}
		stored, err := q.UpdatePassPrice(ctx, eventdb.UpdatePassPriceParams{
			ID: id, Version: row.Version, Name: in.Name, Description: in.Description,
			PriceAmount: *in.Amount, Visibility: string(in.Visibility),
		})
		if postgres.IsUniqueViolation(err, "pass_prices_pass_id_name_key") {
			return ErrPassPriceNameTaken
		}
		if err != nil {
			return fmt.Errorf("update pass price %s: %w", id, err)
		}
		updated = toPassPrice(stored)
		return nil
	})
	if err != nil {
		return PassPrice{}, err
	}
	return updated, nil
}

// Delete removes the price option with this id. It fails with ErrPassPriceNotFound,
// ErrPassSetupLocked or ErrVersionMismatch. A pass may be left without options while it is a
// draft; announcing it will need at least one (M1 step 10).
func (s *PassPriceService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	return s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.PassPrice) error {
		if _, err := q.DeletePassPrice(ctx, eventdb.DeletePassPriceParams{ID: id, Version: row.Version}); err != nil {
			return fmt.Errorf("delete pass price %s: %w", id, err)
		}
		return nil // exactly one row: the option is locked and its version was just checked
	})
}

// change runs the checks Update and Delete share, in one transaction, and then fn, in the order
// of TicketTypeService.change: read the option to learn its pass, lock the pass and check it is a
// draft, lock the option and read it again, check the version.
func (s *PassPriceService) change(ctx context.Context, id uuid.UUID, version int,
	fn func(q *eventdb.Queries, row eventdb.PassPrice) error) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetPassPrice(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassPriceNotFound
		}
		if err != nil {
			return fmt.Errorf("get pass price %s: %w", id, err)
		}
		if _, err := lockPassSetup(ctx, q, row.PassID); errors.Is(err, ErrPassNotFound) {
			return ErrPassPriceNotFound // the pass was deleted after the read above, and the option with it
		} else if err != nil {
			return err
		}

		row, err = q.GetPassPriceForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassPriceNotFound // deleted between the first read and the lock
		}
		if err != nil {
			return fmt.Errorf("lock pass price %s: %w", id, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		return fn(q, row)
	})
}
