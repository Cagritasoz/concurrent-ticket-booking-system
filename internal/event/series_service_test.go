package event_test

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// addSeries creates a series through the service.
func addSeries(t *testing.T, service *event.SeriesService, name string) event.Series {
	t.Helper()
	s, err := service.Create(t.Context(), event.SeriesInput{Name: name})
	if err != nil {
		t.Fatalf("Create series %q: %v", name, err)
	}
	return s
}

// checkUnknownSeries fails the test unless err is the field error for an unknown series_id.
func checkUnknownSeries(t *testing.T, what string, err error) {
	t.Helper()
	var invalid *event.ValidationError
	want := []event.FieldError{{Field: "series_id", Message: "no series has this id"}}
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("%s: got %v, want %v", what, err, want)
	}
}

// inSeries is an update that only changes the event's series.
func inSeries(id *uuid.UUID) func(*event.EventInput) error {
	return func(in *event.EventInput) error { in.SeriesID = id; return nil }
}

func TestSeriesService_CreateGetAndUpdate(t *testing.T) {
	service := event.NewSeriesService(newEventTree(t).pool)

	created, err := service.Create(t.Context(), event.SeriesInput{Name: " Hamlet ", Description: new(" The 2027 run. ")})
	if err != nil || created.Name != "Hamlet" || *created.Description != "The 2027 run." || created.Version != 1 {
		t.Fatalf("Create: got %+v, %v; want it cleaned, version 1", created, err)
	}
	if got, err := service.Get(t.Context(), created.ID); err != nil || !reflect.DeepEqual(got, created) {
		t.Errorf("Get: got %+v, %v; want %+v", got, err, created)
	}
	updated, err := service.Update(t.Context(), created.ID, 1, func(in *event.SeriesInput) error {
		in.Name, in.Description = "Hamlet 2027", nil
		return nil
	})
	if err != nil || updated.Name != "Hamlet 2027" || updated.Description != nil || updated.Version != 2 {
		t.Errorf("Update: got %+v, %v; want the new values, version 2", updated, err)
	}

	boom := errors.New("boom")
	for _, tt := range []struct {
		name    string
		id      uuid.UUID
		version int
		change  error
		want    error
	}{
		{"unknown id", uuid.New(), 1, nil, event.ErrSeriesNotFound},
		{"stale version", created.ID, 1, nil, event.ErrVersionMismatch},
		{"change fails", created.ID, 2, boom, boom},
	} {
		_, err := service.Update(t.Context(), tt.id, tt.version, func(in *event.SeriesInput) error {
			in.Name = "X"
			return tt.change
		})
		if !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, err, tt.want)
		}
	}
	if _, err := service.Get(t.Context(), uuid.New()); !errors.Is(err, event.ErrSeriesNotFound) {
		t.Errorf("Get unknown: got %v, want ErrSeriesNotFound", err)
	}

	// Create and Update check the same rules, and store nothing when one is broken.
	want := []event.FieldError{{Field: "name", Message: "is required"},
		{Field: "description", Message: "must be at most 5000 characters"}}
	bad := event.SeriesInput{Name: " ", Description: new(strings.Repeat("x", 5001))}
	_, createErr := service.Create(t.Context(), bad)
	_, updateErr := service.Update(t.Context(), created.ID, 2, func(in *event.SeriesInput) error { *in = bad; return nil })
	for _, err := range []error{createErr, updateErr} {
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
			t.Errorf("invalid input: got %v, want %v", err, want)
		}
	}
	page, err := service.List(t.Context(), nil, 10)
	if err != nil || len(page.Series) != 1 || !reflect.DeepEqual(page.Series[0], updated) {
		t.Errorf("stored: got %+v, %v; want only %+v", page.Series, err, updated)
	}
}

func TestSeriesServiceList_ByNameInPages(t *testing.T) {
	service := event.NewSeriesService(newEventTree(t).pool)
	c, a, b := addSeries(t, service, "Macbeth"), addSeries(t, service, "Amadeus"), addSeries(t, service, "hamlet")

	page, err := service.List(t.Context(), nil, 2)
	if err != nil || len(page.Series) != 2 || page.Series[0].ID != a.ID || page.Series[1].ID != b.ID || page.Next == nil {
		t.Fatalf("first page: got %+v, %v; want Amadeus, hamlet and a cursor", page, err)
	}
	page, err = service.List(t.Context(), page.Next, 2)
	if err != nil || len(page.Series) != 1 || page.Series[0].ID != c.ID || page.Next != nil {
		t.Errorf("second page: got %+v, %v; want Macbeth and no cursor", page, err)
	}
	for _, limit := range []int{0, 101} {
		var invalid *event.ValidationError
		if _, err := service.List(t.Context(), nil, limit); !errors.As(err, &invalid) {
			t.Errorf("limit %d: got %v, want a *ValidationError", limit, err)
		}
	}
}

func TestSeriesServiceUpdate_ConcurrentUpdatesOfOneVersionHaveOneWinner(t *testing.T) {
	service := event.NewSeriesService(newEventTree(t).pool)
	s := addSeries(t, service, "Hamlet")

	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, errs[i] = service.Update(t.Context(), s.ID, 1, func(in *event.SeriesInput) error {
				in.Description = new("changed")
				return nil
			})
		})
	}
	wg.Wait()

	var won int
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, event.ErrVersionMismatch):
			t.Errorf("got %v, want nil or ErrVersionMismatch", err)
		}
	}
	if won != 1 {
		t.Errorf("%d updates succeeded, want 1", won)
	}
}

// Another admin's change commits while this one waits for the row: the version is read after the
// lock, so it is a mismatch and not a database error.
func TestSeriesServiceUpdate_WaitsForAChangeInProgress(t *testing.T) {
	pool := newEventTree(t).pool
	service := event.NewSeriesService(pool)
	s := addSeries(t, service, "Hamlet")

	other, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = other.Rollback(t.Context()) }()
	if _, err := eventdb.New(other).UpdateSeries(t.Context(),
		eventdb.UpdateSeriesParams{ID: s.ID, Version: 1, Name: "Macbeth"}); err != nil {
		t.Fatalf("UpdateSeries: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := service.Update(t.Context(), s.ID, 1, func(in *event.SeriesInput) error {
			in.Name = "Hamlet 2027"
			return nil
		})
		done <- err
	}()
	waitForALockWait(t, pool)
	if err := other.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("got %v, want ErrVersionMismatch", err)
	}
}

// A draft is created in a series, or joins, moves and leaves with an update; other updates keep
// its series.
func TestEventService_SeriesOfAnEvent(t *testing.T) {
	tree := newEventTree(t)
	service := event.NewSeriesService(tree.pool)
	hamlet, macbeth := addSeries(t, service, "Hamlet"), addSeries(t, service, "Macbeth")

	in := show(tree.layout.ID, "Opening night", 14)
	in.SeriesID = &hamlet.ID
	e := addEvent(t, tree, in)
	if e.SeriesID == nil || *e.SeriesID != hamlet.ID {
		t.Fatalf("created in series %v, want %s", e.SeriesID, hamlet.ID)
	}

	rename := func(in *event.EventInput) error { in.Name = "Premiere"; return nil }
	for _, step := range []struct {
		name   string
		change func(*event.EventInput) error
		want   *uuid.UUID
	}{
		{"rename", rename, &hamlet.ID},
		{"move", inSeries(&macbeth.ID), &macbeth.ID},
		{"leave", inSeries(nil), nil},
		{"join", inSeries(&hamlet.ID), &hamlet.ID},
	} {
		updated, err := tree.events.Update(t.Context(), e.ID, e.Version, step.change)
		if err != nil || !reflect.DeepEqual(updated.SeriesID, step.want) {
			t.Fatalf("%s: got series %v, %v; want %v", step.name, updated.SeriesID, err, step.want)
		}
		e = updated
	}

	unknown := show(tree.layout.ID, "X", 20)
	unknown.SeriesID = new(uuid.New())
	_, err := tree.events.Create(t.Context(), unknown)
	checkUnknownSeries(t, "create", err)
	_, err = tree.events.Update(t.Context(), e.ID, e.Version, inSeries(new(uuid.New())))
	checkUnknownSeries(t, "update", err)
	checkEventUnchanged(t, tree.events, e)

	// Once it isn't a draft, its series doesn't change here either.
	setStatus(t, tree, e.ID, event.EventSubmitted)
	if _, err := tree.events.Update(t.Context(), e.ID, e.Version+1, inSeries(nil)); !errors.Is(err, event.ErrEventNotDraft) {
		t.Errorf("leave once submitted: got %v, want ErrEventNotDraft", err)
	}
}

func TestEventServiceListBySeries(t *testing.T) {
	tree := newEventTree(t)
	service := event.NewSeriesService(tree.pool)
	series, empty := addSeries(t, service, "Hamlet"), addSeries(t, service, "Macbeth")
	add := func(name string, day int) event.Event {
		in := show(tree.layout.ID, name, day)
		in.SeriesID = &series.ID
		return addEvent(t, tree, in)
	}
	third, first, second := add("third", 20), add("first", 10), add("second", 15)
	setStatus(t, tree, second.ID, event.EventAnnounced) // every status is listed
	addEvent(t, tree, show(tree.layout.ID, "no series", 12))

	page, err := tree.events.ListBySeries(t.Context(), series.ID, nil, 2)
	if err != nil || len(page.Events) != 2 || page.Events[0].ID != first.ID || page.Events[1].ID != second.ID || page.Next == nil {
		t.Fatalf("first page: got %+v, %v; want first, second and a cursor", page, err)
	}
	page, err = tree.events.ListBySeries(t.Context(), series.ID, page.Next, 2)
	if err != nil || len(page.Events) != 1 || page.Events[0].ID != third.ID || page.Next != nil {
		t.Errorf("second page: got %+v, %v; want third and no cursor", page, err)
	}
	if page, err := tree.events.ListBySeries(t.Context(), empty.ID, nil, 2); err != nil || page.Events == nil || len(page.Events) != 0 {
		t.Errorf("empty series: got %+v, %v; want an empty page", page, err)
	}
	if _, err := tree.events.ListBySeries(t.Context(), uuid.New(), nil, 2); !errors.Is(err, event.ErrSeriesNotFound) {
		t.Errorf("unknown series: got %v, want ErrSeriesNotFound", err)
	}
	for _, limit := range []int{0, 101} {
		var invalid *event.ValidationError
		if _, err := tree.events.ListBySeries(t.Context(), series.ID, nil, limit); !errors.As(err, &invalid) {
			t.Errorf("limit %d: got %v, want a *ValidationError", limit, err)
		}
	}
}

// Only an empty series is deleted; the events of any status and the passes each keep it.
func TestSeriesServiceDelete(t *testing.T) {
	tree := newEventTree(t)
	service := event.NewSeriesService(tree.pool)
	series, withPass := addSeries(t, service, "Hamlet"), addSeries(t, service, "Festival")
	in := show(tree.layout.ID, "Opening night", 14)
	in.SeriesID = &series.ID
	e := addEvent(t, tree, in)
	if _, err := tree.pool.Exec(t.Context(),
		`INSERT INTO passes (series_id, name, kind, currency) VALUES ($1, 'Weekend', 'standing', 'TRY')`, withPass.ID); err != nil {
		t.Fatalf("insert pass: %v", err)
	}

	check := func(name string, id uuid.UUID, version int, want error) {
		t.Helper()
		if err := service.Delete(t.Context(), id, version); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
	}
	check("other version", series.ID, 2, event.ErrVersionMismatch)
	check("with an event", series.ID, 1, event.ErrSeriesHasEvents)
	check("with a pass", withPass.ID, 1, event.ErrSeriesHasPasses)
	if _, err := tree.events.Update(t.Context(), e.ID, 1, inSeries(nil)); err != nil {
		t.Fatalf("leave: %v", err)
	}
	check("empty", series.ID, 1, nil)
	check("deleted again", series.ID, 1, event.ErrSeriesNotFound)
}

// The join commits first: the delete, which waited for it, is refused.
func TestSeriesServiceDelete_WaitsForAnEventJoining(t *testing.T) {
	tree := newEventTree(t)
	service := event.NewSeriesService(tree.pool)
	series := addSeries(t, service, "Hamlet")

	join, err := tree.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = join.Rollback(t.Context()) }()
	in := show(tree.layout.ID, "Opening night", 14)
	if _, err := eventdb.New(join).CreateEvent(t.Context(), eventdb.CreateEventParams{
		LayoutID: tree.layout.ID, HallID: tree.hall.ID, SeriesID: &series.ID, Name: in.Name,
		StartsAt: in.StartsAt, EndsAt: in.EndsAt, Currency: in.Currency,
	}); err != nil {
		t.Fatalf("join: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- service.Delete(t.Context(), series.ID, 1) }()
	waitForALockWait(t, tree.pool)
	if err := join.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrSeriesHasEvents) {
		t.Errorf("delete: got %v, want ErrSeriesHasEvents", err)
	}
}

// The delete commits first: creating an event in the series, or moving one in, waited for it and
// is refused.
func TestEventService_JoiningASeriesBeingDeletedIsRefused(t *testing.T) {
	joins := map[string]func(t *testing.T, tree eventTree, e event.Event, seriesID uuid.UUID) error{
		"create": func(t *testing.T, tree eventTree, _ event.Event, seriesID uuid.UUID) error {
			in := show(tree.layout.ID, "Opening night", 20)
			in.SeriesID = &seriesID
			_, err := tree.events.Create(t.Context(), in)
			return err
		},
		"update": func(t *testing.T, tree eventTree, e event.Event, seriesID uuid.UUID) error {
			_, err := tree.events.Update(t.Context(), e.ID, e.Version, inSeries(&seriesID))
			return err
		},
	}
	for name, join := range joins {
		t.Run(name, func(t *testing.T) {
			tree := newEventTree(t)
			series := addSeries(t, event.NewSeriesService(tree.pool), "Hamlet")
			e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))

			deletion, err := tree.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = deletion.Rollback(t.Context()) }()
			if n, err := eventdb.New(deletion).DeleteSeries(t.Context(),
				eventdb.DeleteSeriesParams{ID: series.ID, Version: 1}); n != 1 || err != nil {
				t.Fatalf("delete: %d, %v", n, err)
			}

			done := make(chan error, 1)
			go func() { done <- join(t, tree, e, series.ID) }()
			waitForALockWait(t, tree.pool)
			if err := deletion.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			checkUnknownSeries(t, name, <-done)
			checkEventUnchanged(t, tree.events, e)
		})
	}
}

func TestSeriesService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tree := newEventTree(t)
	service := event.NewSeriesService(tree.pool)
	s := addSeries(t, service, "Hamlet")
	tree.pool.Close() // every query now fails; Close may be called again by the cleanup

	calls := map[string]func() error{
		"Get":    func() error { _, err := service.Get(t.Context(), s.ID); return err },
		"Create": func() error { _, err := service.Create(t.Context(), event.SeriesInput{Name: "X"}); return err },
		"List":   func() error { _, err := service.List(t.Context(), nil, 10); return err },
		"Update": func() error {
			_, err := service.Update(t.Context(), s.ID, 1, func(*event.SeriesInput) error { return nil })
			return err
		},
		"Delete":       func() error { return service.Delete(t.Context(), s.ID, 1) },
		"ListBySeries": func() error { _, err := tree.events.ListBySeries(t.Context(), s.ID, nil, 10); return err },
	}
	for name, call := range calls {
		err := call()
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) {
			t.Errorf("%s: got %v, want a database error", name, err)
		}
		for _, moduleErr := range []error{event.ErrSeriesNotFound, event.ErrSeriesHasEvents,
			event.ErrSeriesHasPasses, event.ErrVersionMismatch} {
			if errors.Is(err, moduleErr) {
				t.Errorf("%s: got %v, want a database error", name, err)
			}
		}
	}
}
