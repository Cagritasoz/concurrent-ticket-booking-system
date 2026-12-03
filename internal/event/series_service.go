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

// SeriesService holds the rules for event series. It is safe for concurrent use; one instance
// serves every request. A series is outside the venue tree, so nothing above it is ever locked.
// Which series an event is in belongs to the event (EventInput.SeriesID, EventService).
type SeriesService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewSeriesService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewSeriesService(pool *pgxpool.Pool) *SeriesService {
	return &SeriesService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the series with this id, or ErrSeriesNotFound.
func (s *SeriesService) Get(ctx context.Context, id uuid.UUID) (Series, error) {
	row, err := s.queries.GetSeries(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Series{}, ErrSeriesNotFound
	}
	if err != nil {
		return Series{}, fmt.Errorf("get series %s: %w", id, err)
	}
	return toSeries(row), nil
}

// Create checks the input and stores it as a new series, or returns a *ValidationError.
func (s *SeriesService) Create(ctx context.Context, in SeriesInput) (Series, error) {
	in, err := in.clean()
	if err != nil {
		return Series{}, err
	}
	row, err := s.queries.CreateSeries(ctx, eventdb.CreateSeriesParams{Name: in.Name, Description: in.Description})
	if err != nil {
		return Series{}, fmt.Errorf("create series: %w", err)
	}
	return toSeries(row), nil
}

// The page sizes of List, as for venues.
const (
	DefaultSeriesPageSize = 20
	MaxSeriesPageSize     = 100
)

// SeriesCursor is a position in the series list, which is sorted by name ignoring case and then
// id, like VenueCursor: a page starts right after it.
type SeriesCursor struct {
	Name string
	ID   uuid.UUID
}

// SeriesPage is one page of series. Next is where the next page starts, nil on the last page.
type SeriesPage struct {
	Series []Series
	Next   *SeriesCursor
}

// List returns up to limit series by name (then id), starting after the cursor; a nil cursor
// starts at the beginning. It is keyset pagination, as VenueService.List explains. A limit
// outside 1..MaxSeriesPageSize is a *ValidationError.
func (s *SeriesService) List(ctx context.Context, after *SeriesCursor, limit int) (SeriesPage, error) {
	if limit < 1 || limit > MaxSeriesPageSize {
		return SeriesPage{}, &ValidationError{Fields: []FieldError{
			{Field: "limit", Message: fmt.Sprintf("must be between 1 and %d", MaxSeriesPageSize)},
		}}
	}

	// One row more than asked for tells whether another page follows, as in VenueService.List.
	params := eventdb.ListSeriesParams{PageSize: int32(limit + 1)}
	if after != nil {
		params.AfterName, params.AfterID = after.Name, after.ID
	}
	rows, err := s.queries.ListSeries(ctx, params)
	if err != nil {
		return SeriesPage{}, fmt.Errorf("list series: %w", err)
	}

	var page SeriesPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &SeriesCursor{Name: last.Name, ID: last.ID}
	}
	page.Series = make([]Series, len(rows))
	for i, row := range rows {
		page.Series[i] = toSeries(row)
	}
	return page, nil
}

// Update changes the series with this id and returns it as stored, like VenueService.Update:
// change gets the series' current values while the row is locked, and the result is checked with
// the rules of Create. It fails, storing nothing, with ErrSeriesNotFound, ErrVersionMismatch, an
// error from change, or a *ValidationError.
func (s *SeriesService) Update(ctx context.Context, id uuid.UUID, version int, change func(in *SeriesInput) error) (Series, error) {
	expected := toVersion(version)
	var updated Series
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetSeriesForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSeriesNotFound
		}
		if err != nil {
			return fmt.Errorf("lock series %s: %w", id, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}

		in := toSeries(row).input()
		if err := change(&in); err != nil {
			return err
		}
		in, err = in.clean()
		if err != nil {
			return err
		}
		stored, err := q.UpdateSeries(ctx, eventdb.UpdateSeriesParams{
			ID: id, Version: row.Version, Name: in.Name, Description: in.Description,
		})
		if err != nil {
			return fmt.Errorf("update series %s: %w", id, err)
		}
		updated = toSeries(stored)
		return nil
	})
	if err != nil {
		return Series{}, err
	}
	return updated, nil
}

// Delete removes the series with this id if it is empty. It fails with ErrSeriesNotFound,
// ErrVersionMismatch, ErrSeriesHasEvents (of any status) or ErrSeriesHasPasses.
//
// There is no SELECT for events first: an event could join right after it. The foreign keys
// decide, so when an event joins at the same moment, either the join commits first and this is
// refused, or the series is gone and the join is (see EventService).
func (s *SeriesService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	deleted, err := s.queries.DeleteSeries(ctx, eventdb.DeleteSeriesParams{ID: id, Version: toVersion(version)})
	switch {
	case postgres.IsForeignKeyViolation(err, "events_series_id_fkey"):
		return ErrSeriesHasEvents
	case postgres.IsForeignKeyViolation(err, "passes_series_id_fkey"):
		return ErrSeriesHasPasses
	case err != nil:
		return fmt.Errorf("delete series %s: %w", id, err)
	}
	if deleted > 0 {
		return nil
	}
	// No series has this id, or its version is different: Get tells them apart.
	if _, err := s.Get(ctx, id); err != nil {
		return err // ErrSeriesNotFound, or the database failed
	}
	return ErrVersionMismatch
}
