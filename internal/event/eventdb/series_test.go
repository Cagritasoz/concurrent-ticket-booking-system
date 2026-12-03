package eventdb_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// createSeries stores a series and returns it.
func createSeries(t *testing.T, q *eventdb.Queries, name string) eventdb.EventSeries {
	t.Helper()
	s, err := q.CreateSeries(t.Context(), eventdb.CreateSeriesParams{Name: name})
	if err != nil {
		t.Fatalf("CreateSeries %q: %v", name, err)
	}
	return s
}

func TestCreateSeries_StoresEveryColumn(t *testing.T) {
	q := eventdb.New(newPool(t))

	for name, params := range map[string]eventdb.CreateSeriesParams{
		"all columns":           {Name: "Hamlet", Description: new("The 2027 run.")},
		"only required columns": {Name: "Hamlet"}, // names can repeat
	} {
		t.Run(name, func(t *testing.T) {
			created, err := q.CreateSeries(t.Context(), params)
			if err != nil {
				t.Fatalf("CreateSeries: %v", err)
			}
			got, err := q.GetSeries(t.Context(), created.ID)
			if err != nil {
				t.Fatalf("GetSeries: %v", err)
			}
			if got.ID == uuid.Nil() || got.Version != 1 || got.Name != params.Name ||
				!equalPtr(got.Description, params.Description) ||
				got.CreatedAt.IsZero() || !got.UpdatedAt.Equal(got.CreatedAt) {
				t.Errorf("got %+v, want the columns of %+v, a generated id, version 1", got, params)
			}
		})
	}
}

func TestGetSeries_UnknownIDIsErrNoRows(t *testing.T) {
	q := eventdb.New(newPool(t))

	if _, err := q.GetSeries(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetSeries: got %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.GetSeriesForUpdate(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetSeriesForUpdate: got %v, want pgx.ErrNoRows", err)
	}
}

func TestListSeries_ByNameInPages(t *testing.T) {
	q := eventdb.New(newPool(t))
	for _, name := range []string{"hamlet", "Zorba", "Amadeus"} {
		createSeries(t, q, name)
	}
	// Equal names, ignoring case, are ordered by id, also across a page's end.
	tieA, tieB := createSeries(t, q, "Macbeth"), createSeries(t, q, "MACBETH")
	wantTie := []string{"Macbeth", "MACBETH"}
	if tieA.ID.Compare(tieB.ID) > 0 {
		wantTie = []string{"MACBETH", "Macbeth"}
	}

	var got []string
	params := eventdb.ListSeriesParams{PageSize: 3}
	for {
		page, err := q.ListSeries(t.Context(), params)
		if err != nil {
			t.Fatalf("ListSeries: %v", err)
		}
		for _, s := range page {
			got = append(got, s.Name)
		}
		if len(page) < 3 {
			break
		}
		last := page[len(page)-1]
		params.AfterName, params.AfterID = last.Name, last.ID
	}
	if want := []string{"Amadeus", "hamlet", wantTie[0], wantTie[1], "Zorba"}; !equalNames(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestUpdateSeries_ChecksTheVersion(t *testing.T) {
	q := eventdb.New(newPool(t))
	created := createSeries(t, q, "Hamlet")

	params := eventdb.UpdateSeriesParams{ID: created.ID, Version: 1, Name: "Hamlet 2027", Description: new("Extended.")}
	updated, err := q.UpdateSeries(t.Context(), params)
	if err != nil {
		t.Fatalf("UpdateSeries: %v", err)
	}
	if updated.Name != "Hamlet 2027" || !equalPtr(updated.Description, params.Description) ||
		updated.Version != 2 || !updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("got %+v, want the new values, version 2, a later updated_at", updated)
	}

	if _, err := q.UpdateSeries(t.Context(), params); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("a stale version: got %v, want pgx.ErrNoRows", err)
	}
	params.ID, params.Version = uuid.New(), 1
	if _, err := q.UpdateSeries(t.Context(), params); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("an unknown id: got %v, want pgx.ErrNoRows", err)
	}
}

// An event joins and leaves a series through UpdateEvent. While one is in it, whatever its
// status, the series can't be deleted.
func TestDeleteSeries_OnlyAnEmptyOne(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	series := createSeries(t, q, "Hamlet")
	e := createEvent(t, q, eventIn(layout, "Opening night", 14))

	move := func(seriesID *uuid.UUID) {
		t.Helper()
		var err error
		e, err = q.UpdateEvent(t.Context(), eventdb.UpdateEventParams{
			ID: e.ID, Version: e.Version, LayoutID: e.LayoutID, HallID: e.HallID, SeriesID: seriesID,
			Name: e.Name, StartsAt: e.StartsAt, EndsAt: e.EndsAt, Currency: e.Currency,
		})
		if err != nil || !equalPtr(e.SeriesID, seriesID) {
			t.Fatalf("move to series %v: got %v, %v", seriesID, e.SeriesID, err)
		}
	}
	del := func(version int32) (int64, error) {
		return q.DeleteSeries(t.Context(), eventdb.DeleteSeriesParams{ID: series.ID, Version: version})
	}

	move(&series.ID)
	if _, err := del(1); !postgres.IsForeignKeyViolation(err, "events_series_id_fkey") {
		t.Errorf("with an event: got %v, want a violation of events_series_id_fkey", err)
	}
	move(nil)
	if n, err := del(7); n != 0 || err != nil {
		t.Errorf("a wrong version: got %d, %v; want 0 rows", n, err)
	}
	if n, err := del(1); n != 1 || err != nil {
		t.Errorf("empty: got %d, %v; want 1 row", n, err)
	}
	if n, err := del(1); n != 0 || err != nil {
		t.Errorf("already deleted: got %d, %v; want 0 rows", n, err)
	}
}

// A series holding only passes isn't empty either.
func TestDeleteSeries_RefusedWithAPass(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	series := createSeries(t, q, "Summer festival")
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO passes (series_id, name, kind, currency) VALUES ($1, 'Weekend pass', 'standing', 'TRY')`,
		series.ID); err != nil {
		t.Fatalf("insert pass: %v", err)
	}
	_, err := q.DeleteSeries(t.Context(), eventdb.DeleteSeriesParams{ID: series.ID, Version: 1})
	if !postgres.IsForeignKeyViolation(err, "passes_series_id_fkey") {
		t.Errorf("got %v, want a violation of passes_series_id_fkey", err)
	}
}

func TestListSeriesEvents_EveryStatusByStartTimeInPages(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	series, other := createSeries(t, q, "Hamlet"), createSeries(t, q, "Macbeth")

	add := func(name string, day int, seriesID *uuid.UUID) eventdb.Event {
		params := eventIn(layout, name, day)
		params.SeriesID = seriesID
		return createEvent(t, q, params)
	}
	add("third", 20, &series.ID)
	add("first", 10, &series.ID)
	second := add("second", 15, &series.ID)
	setEventStatus(t, pool, second.ID, "announced")
	tieA, tieB := add("tie a", 25, &series.ID), add("tie b", 25, &series.ID)
	wantTie := []string{"tie a", "tie b"}
	if tieA.ID.Compare(tieB.ID) > 0 {
		wantTie = []string{"tie b", "tie a"}
	}
	add("another series", 12, &other.ID)
	add("no series", 13, nil)

	var got []string
	params := eventdb.ListSeriesEventsParams{SeriesID: series.ID, AfterStartsAt: time.Time{}, PageSize: 2}
	for {
		page, err := q.ListSeriesEvents(t.Context(), params)
		if err != nil {
			t.Fatalf("ListSeriesEvents: %v", err)
		}
		got = append(got, eventNames(page)...)
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1]
		params.AfterStartsAt, params.AfterID = last.StartsAt, last.ID
	}
	if want := append([]string{"first", "second", "third"}, wantTie...); !equalNames(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	none, err := q.ListSeriesEvents(t.Context(), eventdb.ListSeriesEventsParams{SeriesID: uuid.New(), PageSize: 2})
	if err != nil || len(none) != 0 {
		t.Errorf("unknown series: got %v, %v; want none", none, err)
	}
}
