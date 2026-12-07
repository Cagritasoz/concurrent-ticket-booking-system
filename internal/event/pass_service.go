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

// PassService holds the rules for passes, like EventService for events. It is safe for concurrent
// use; one instance serves every request.
//
// A pass belongs to a series, which is never locked: the foreign key keeps a series with passes
// from being deleted, as for events. Changes lock the pass (FOR UPDATE) and need it to be a draft:
// the lifecycle (M1 step 10) announces and cancels it.
type PassService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewPassService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewPassService(pool *pgxpool.Pool) *PassService {
	return &PassService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the pass with this id, whatever its status, or ErrPassNotFound.
func (s *PassService) Get(ctx context.Context, id uuid.UUID) (Pass, error) {
	row, err := s.queries.GetPass(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Pass{}, ErrPassNotFound
	}
	if err != nil {
		return Pass{}, fmt.Errorf("get pass %s: %w", id, err)
	}
	return toPass(row), nil
}

// Create checks the input and stores it as a new draft pass of the series. It fails, storing
// nothing, with a *ValidationError, ErrSeriesNotFound or ErrPassNameTaken.
//
// One INSERT, no transaction: the unique index and the foreign key are the checks, so a pass of
// the same name, or a deletion of the series, at the same moment can't slip past them.
func (s *PassService) Create(ctx context.Context, seriesID uuid.UUID, in PassInput) (Pass, error) {
	in, err := in.clean(nil)
	if err != nil {
		return Pass{}, err
	}
	row, err := s.queries.CreatePass(ctx, eventdb.CreatePassParams{
		SeriesID: seriesID, Name: in.Name, Description: in.Description, Kind: string(in.Kind),
		SeatSelection: in.seatSelection(), Currency: in.Currency, PerCustomerLimit: in.limit(), OnSaleAt: in.OnSaleAt,
	})
	switch {
	case postgres.IsUniqueViolation(err, "passes_series_id_name_key"):
		return Pass{}, ErrPassNameTaken
	case postgres.IsForeignKeyViolation(err, "passes_series_id_fkey"):
		return Pass{}, ErrSeriesNotFound
	case err != nil:
		return Pass{}, fmt.Errorf("create pass of series %s: %w", seriesID, err)
	}
	return toPass(row), nil
}

// List returns every pass of the series, of every status, by name. There is no paging: a series
// has only a few passes. An unknown series is ErrSeriesNotFound, not an empty list.
func (s *PassService) List(ctx context.Context, seriesID uuid.UUID) ([]Pass, error) {
	rows, err := s.queries.ListPasses(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("list passes of series %s: %w", seriesID, err)
	}
	if len(rows) == 0 {
		// No passes, or no such series: GetSeries tells them apart.
		if _, err := s.queries.GetSeries(ctx, seriesID); errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSeriesNotFound
		} else if err != nil {
			return nil, fmt.Errorf("get series %s: %w", seriesID, err)
		}
	}
	passes := make([]Pass, len(rows))
	for i, row := range rows {
		passes[i] = toPass(row)
	}
	return passes, nil
}

// Update changes the draft pass with this id and returns it as stored, like EventService.Update:
// change gets the pass's current values while the row is locked, and the result is checked with
// the rules of Create, plus that the kind and seat selection stay as they are. It fails, storing
// nothing, with ErrPassNotFound, ErrVersionMismatch, ErrPassNotDraft, an error from change, a
// *ValidationError or ErrPassNameTaken.
func (s *PassService) Update(ctx context.Context, id uuid.UUID, version int, change func(in *PassInput) error) (Pass, error) {
	var updated Pass
	err := s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.Pass) error {
		if PassStatus(row.Status) != PassDraft {
			return ErrPassNotDraft
		}
		current := toPass(row)
		in := current.input()
		if err := change(&in); err != nil {
			return err
		}
		in, err := in.clean(&current)
		if err != nil {
			return err
		}
		if in.Currency != row.Currency {
			// The price options are amounts in the currency. They are only added with the pass
			// locked, so none can be between this check and the commit, as for an event's prices.
			hasPrices, err := q.PassHasPrices(ctx, id)
			if err != nil {
				return fmt.Errorf("check prices of pass %s: %w", id, err)
			}
			if hasPrices {
				return ErrPassHasPrices
			}
		}
		stored, err := q.UpdatePass(ctx, eventdb.UpdatePassParams{
			ID: id, Version: row.Version, Name: in.Name, Description: in.Description,
			Currency: in.Currency, PerCustomerLimit: in.limit(), OnSaleAt: in.OnSaleAt,
		})
		if postgres.IsUniqueViolation(err, "passes_series_id_name_key") {
			return ErrPassNameTaken
		}
		if postgres.IsForeignKeyViolation(err, "pass_events_pass_id_fkey") {
			// The events are sold in the pass's currency, and pass_events_pass_id_fkey holds it in
			// place while it covers any. The pass is locked, so the answer is the current one.
			return ErrPassHasEvents
		}
		if err != nil {
			return fmt.Errorf("update pass %s: %w", id, err)
		}
		updated = toPass(stored)
		return nil
	})
	if err != nil {
		return Pass{}, err
	}
	return updated, nil
}

// Delete removes the draft pass with this id, with its price options and covered events (ON
// DELETE CASCADE). It fails with ErrPassNotFound, ErrVersionMismatch or ErrPassAnnounced: an
// announced or cancelled pass may have been sold, so it stays (cancel it instead).
func (s *PassService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	return s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.Pass) error {
		if PassStatus(row.Status) != PassDraft {
			return ErrPassAnnounced
		}
		deleted, err := q.DeletePass(ctx, eventdb.DeletePassParams{ID: id, Version: row.Version})
		if err != nil {
			return fmt.Errorf("delete pass %s: %w", id, err)
		}
		if deleted != 1 {
			// The row is locked and its version was just checked, so it can't be gone.
			return fmt.Errorf("delete pass %s: deleted %d rows, want 1", id, deleted)
		}
		return nil
	})
}

// change runs fn in a transaction with the pass locked (FOR UPDATE) and its version checked. The
// version comes before the status, as for events: announcing a pass changes its version, so a
// caller who missed that should read it again first.
func (s *PassService) change(ctx context.Context, id uuid.UUID, version int,
	fn func(q *eventdb.Queries, row eventdb.Pass) error) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := q.GetPassForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPassNotFound
		}
		if err != nil {
			return fmt.Errorf("lock pass %s: %w", id, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		return fn(q, row)
	})
}
