package event_test

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// eventTree is a venue, a hall and an active layout "Concert" in it (with a standing section),
// and the services to work on them.
type eventTree struct {
	sectionTree
	events *event.EventService
}

func newEventTree(t *testing.T) eventTree {
	t.Helper()
	tree := newSectionTree(t)
	createSection(t, tree, floor("Floor"))
	tree.layout = activate(t, tree)
	return eventTree{sectionTree: tree, events: event.NewEventService(tree.pool)}
}

// march returns 20:00 in Istanbul (UTC+3) on the given day of March 2027, a time well in the
// future.
func march(day int) time.Time {
	return time.Date(2027, time.March, day, 20, 0, 0, 0, time.FixedZone("TRT", 3*60*60))
}

// show is a minimal valid event in the layout, from 20:00 to 23:00 on the given day.
func show(layoutID uuid.UUID, name string, day int) event.EventInput {
	return event.EventInput{
		LayoutID: layoutID, Name: name, StartsAt: march(day), EndsAt: march(day).Add(3 * time.Hour), Currency: "TRY",
	}
}

// addEvent creates an event through the service.
func addEvent(t *testing.T, tree eventTree, in event.EventInput) event.Event {
	t.Helper()
	e, err := tree.events.Create(t.Context(), in)
	if err != nil {
		t.Fatalf("Create %q: %v", in.Name, err)
	}
	return e
}

// setStatus moves an event to a status with plain SQL, to set up a test without going through
// each lifecycle step.
func setStatus(t *testing.T, tree eventTree, id uuid.UUID, status event.EventStatus) {
	t.Helper()
	_, err := tree.pool.Exec(t.Context(), `UPDATE events SET status = $2, version = version + 1,
		submitted_at = now(),
		confirmed_at = CASE WHEN $2 IN ('confirmed', 'announced', 'cancelled') THEN now() END,
		announced_at = CASE WHEN $2 IN ('announced', 'cancelled') THEN now() END,
		cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() END
		WHERE id = $1`, id, string(status))
	if err != nil {
		t.Fatalf("set event to %s: %v", status, err)
	}
}

// checkEventUnchanged fails the test unless the stored event is still want.
func checkEventUnchanged(t *testing.T, service *event.EventService, want event.Event) {
	t.Helper()
	got, err := service.Get(t.Context(), want.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored event:\n got  %+v\n want %+v", got, want)
	}
}

func TestEventServiceCreate_StoresTheCleanedInputAsADraft(t *testing.T) {
	tree := newEventTree(t)
	in := show(tree.layout.ID, "  Duman ", 14)
	in.StartsAt = in.StartsAt.Add(123 * time.Nanosecond) // finer than Postgres keeps
	in.Description = new(" The 2027 tour. ")
	in.DoorsOpenAt = new(march(14).Add(-time.Hour))
	in.HallReservedFrom = new(march(14).Add(-4 * time.Hour))
	in.HallReservedUntil = new(march(14).Add(5 * time.Hour))
	in.OnSaleAt = new(march(1))
	in.OffSaleAt = new(march(14).Add(-2 * time.Hour))
	in.PerCustomerLimit = new(6)

	created, err := tree.events.Create(t.Context(), in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	utc := func(t time.Time) *time.Time { return new(t.UTC()) }
	want := event.Event{
		ID: created.ID, LayoutID: tree.layout.ID, HallID: tree.hall.ID, Name: "Duman",
		Description: new("The 2027 tour."), StartsAt: march(14).UTC(), EndsAt: march(14).Add(3 * time.Hour).UTC(),
		DoorsOpenAt: utc(march(14).Add(-time.Hour)), HallReservedFrom: utc(march(14).Add(-4 * time.Hour)),
		HallReservedUntil: utc(march(14).Add(5 * time.Hour)), OnSaleAt: utc(march(1)),
		OffSaleAt: utc(march(14).Add(-2 * time.Hour)), Currency: "TRY", PerCustomerLimit: new(6),
		Status: event.EventDraft, Version: 1, CreatedAt: created.CreatedAt, UpdatedAt: created.CreatedAt,
	}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", created, want)
	}
	checkEventUnchanged(t, tree.events, created) // stored exactly as returned, to the microsecond
}

func TestEventServiceCreate_InvalidInputIsAValidationErrorAndStoresNothing(t *testing.T) {
	tree := newEventTree(t)
	valid := show(tree.layout.ID, "Duman", 14)
	with := func(change func(in *event.EventInput)) event.EventInput {
		in := valid
		change(&in)
		return in
	}

	tests := []struct {
		name string
		in   event.EventInput
		want []event.FieldError
	}{
		{"nothing set", event.EventInput{}, []event.FieldError{
			{Field: "layout_id", Message: "is required"},
			{Field: "name", Message: "is required"},
			{Field: "starts_at", Message: "is required"},
			{Field: "ends_at", Message: "is required"},
			{Field: "currency", Message: "must be a three-letter ISO 4217 code in capital letters, e.g. TRY"},
		}},
		{"in the past", with(func(in *event.EventInput) {
			in.StartsAt, in.EndsAt = time.Date(2020, 1, 1, 20, 0, 0, 0, time.UTC), time.Date(2020, 1, 1, 23, 0, 0, 0, time.UTC)
		}), []event.FieldError{{Field: "starts_at", Message: "must be in the future"}}},
		{"ends when it starts", with(func(in *event.EventInput) { in.EndsAt = in.StartsAt }),
			[]event.FieldError{{Field: "ends_at", Message: "must be after starts_at"}}},
		{"every time in the wrong order", with(func(in *event.EventInput) {
			in.DoorsOpenAt = new(in.StartsAt.Add(time.Minute))
			in.HallReservedFrom = new(in.StartsAt.Add(2 * time.Minute))
			in.HallReservedUntil = new(in.EndsAt.Add(-time.Minute))
			in.OnSaleAt = new(in.StartsAt)
			in.OffSaleAt = new(in.EndsAt.Add(time.Minute))
		}), []event.FieldError{
			{Field: "doors_open_at", Message: "must not be after starts_at"},
			{Field: "hall_reserved_from", Message: "must not be after doors_open_at"},
			{Field: "hall_reserved_until", Message: "must not be before ends_at"},
			{Field: "on_sale_at", Message: "must be before starts_at"},
			{Field: "off_sale_at", Message: "must not be after ends_at"},
		}},
		{"sales closing before they open", with(func(in *event.EventInput) {
			in.OnSaleAt, in.OffSaleAt = new(march(5)), new(march(4))
		}), []event.FieldError{{Field: "off_sale_at", Message: "must be after on_sale_at"}}},
		{"currency and limit", with(func(in *event.EventInput) { in.Currency, in.PerCustomerLimit = "try", new(0) }),
			[]event.FieldError{
				{Field: "currency", Message: "must be a three-letter ISO 4217 code in capital letters, e.g. TRY"},
				{Field: "per_customer_limit", Message: "must be between 1 and 2147483647"},
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tree.events.Create(t.Context(), tt.in)
			var invalid *event.ValidationError
			if !errors.As(err, &invalid) {
				t.Fatalf("got %v, want a *event.ValidationError", err)
			}
			if !reflect.DeepEqual(invalid.Fields, tt.want) {
				t.Errorf("problems:\ngot  %v\nwant %v", invalid.Fields, tt.want)
			}
		})
	}
	if page, err := tree.events.List(t.Context(), event.EventDraft, nil, 10); err != nil || len(page.Events) != 0 {
		t.Errorf("events stored: %d, %v; want none", len(page.Events), err)
	}
}

// An event is created only in an active layout of an active hall and venue. An unknown layout is
// the body's problem (a field error); the others name the step that helps, topmost first.
func TestEventServiceCreate_NeedsAnActiveLayout(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, tree eventTree) uuid.UUID // returns the layout to create in
		want  error
	}{
		{"draft layout", func(t *testing.T, tree eventTree) uuid.UUID {
			return addLayout(t, tree.layouts, tree.hall.ID, "Basketball").ID
		}, event.ErrLayoutNotActive},
		{"archived layout", func(t *testing.T, tree eventTree) uuid.UUID {
			if _, err := tree.layouts.Archive(t.Context(), tree.layout.ID, tree.layout.Version); err != nil {
				t.Fatalf("Archive: %v", err)
			}
			return tree.layout.ID
		}, event.ErrLayoutArchived},
		{"archived hall", func(t *testing.T, tree eventTree) uuid.UUID {
			archiveHall(t, tree.halls, tree.hall)
			return tree.layout.ID
		}, event.ErrHallArchived},
		{"archived venue", func(t *testing.T, tree eventTree) uuid.UUID {
			archiveVenue(t, tree.venues, tree.hall.VenueID)
			return tree.layout.ID
		}, event.ErrVenueArchived},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree := newEventTree(t)
			layoutID := tt.setup(t, tree)
			if _, err := tree.events.Create(t.Context(), show(layoutID, "Duman", 14)); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}

	tree := newEventTree(t)
	_, err := tree.events.Create(t.Context(), show(uuid.New(), "Duman", 14))
	var invalid *event.ValidationError
	want := []event.FieldError{{Field: "layout_id", Message: "no layout has this id"}}
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("unknown layout: got %v, want a *ValidationError with %v", err, want)
	}
}

// The race the layout lock is for: the layout is being deactivated (another transaction holds
// it FOR UPDATE and has made it a draft) while an event is created in it. The create must wait,
// then see the draft and refuse, so no event is ever created in a draft layout.
func TestEventServiceCreate_WaitsForADeactivationInProgressAndIsRefused(t *testing.T) {
	tree := newEventTree(t)
	ctx := t.Context()

	deactivation, err := tree.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = deactivation.Rollback(ctx) }() // a no-op once committed
	if _, err := deactivation.Exec(ctx, "SELECT 1 FROM layouts WHERE id = $1 FOR UPDATE", tree.layout.ID); err != nil {
		t.Fatalf("lock layout: %v", err)
	}
	if _, err := deactivation.Exec(ctx,
		"UPDATE layouts SET status = 'draft', version = version + 1 WHERE id = $1", tree.layout.ID); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	done := make(chan error, 1) // buffered, so the goroutine never blocks on sending
	go func() {
		_, err := tree.events.Create(ctx, show(tree.layout.ID, "Duman", 14))
		done <- err
	}()
	waitForALockWait(t, tree.pool)

	if err := deactivation.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrLayoutNotActive) {
		t.Errorf("create after the deactivation: got %v, want ErrLayoutNotActive", err)
	}
}

// Drafts don't take the hall's time slot, so two can be on the same evening.
func TestEventServiceCreate_DraftsCanShareAnEvening(t *testing.T) {
	tree := newEventTree(t)
	addEvent(t, tree, show(tree.layout.ID, "Duman", 14))

	if _, err := tree.events.Create(t.Context(), show(tree.layout.ID, "Cem Adrian", 14)); err != nil {
		t.Errorf("a second draft on the same evening: %v", err)
	}
}

func TestEventServiceGetAndList(t *testing.T) {
	tree := newEventTree(t)
	third := addEvent(t, tree, show(tree.layout.ID, "third", 20))
	first := addEvent(t, tree, show(tree.layout.ID, "first", 10))
	second := addEvent(t, tree, show(tree.layout.ID, "second", 15))
	announced := addEvent(t, tree, show(tree.layout.ID, "announced", 12))
	setStatus(t, tree, announced.ID, event.EventAnnounced)

	if got, err := tree.events.Get(t.Context(), first.ID); err != nil || !reflect.DeepEqual(got, first) {
		t.Errorf("Get: got %+v, %v; want %+v", got, err, first)
	}
	if _, err := tree.events.Get(t.Context(), uuid.New()); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("Get unknown: got %v, want ErrEventNotFound", err)
	}

	// Pages of 2: by start time, each after the last event of the one before.
	page, err := tree.events.List(t.Context(), event.EventDraft, nil, 2)
	if err != nil || len(page.Events) != 2 || page.Events[0].ID != first.ID || page.Events[1].ID != second.ID || page.Next == nil {
		t.Fatalf("first page: got %+v, %v; want first, second and a cursor", page, err)
	}
	page, err = tree.events.List(t.Context(), event.EventDraft, page.Next, 2)
	if err != nil || len(page.Events) != 1 || page.Events[0].ID != third.ID || page.Next != nil {
		t.Errorf("second page: got %+v, %v; want third and no cursor", page, err)
	}
	if page, err := tree.events.List(t.Context(), event.EventAnnounced, nil, 10); err != nil || len(page.Events) != 1 {
		t.Errorf("announced: got %+v, %v; want one", page, err)
	}

	_, err = tree.events.List(t.Context(), "past", nil, 0)
	var invalid *event.ValidationError
	want := []event.FieldError{
		{Field: "status", Message: "must be draft, submitted, confirmed, announced or cancelled"},
		{Field: "limit", Message: "must be between 1 and 100"},
	}
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("bad status and limit: got %v, want %v", err, want)
	}
}

func TestEventServiceUpdate_ChangesADraft(t *testing.T) {
	tree := newEventTree(t)
	e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))

	updated, err := tree.events.Update(t.Context(), e.ID, 1, func(in *event.EventInput) error {
		in.Name = " Duman – extra show "
		in.StartsAt, in.EndsAt = march(16), march(16).Add(2*time.Hour)
		in.PerCustomerLimit = new(4)
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "Duman – extra show" || !updated.StartsAt.Equal(march(16)) || *updated.PerCustomerLimit != 4 ||
		updated.Version != 2 || updated.Status != event.EventDraft {
		t.Errorf("got %+v; want the new values, version 2, still a draft", updated)
	}
	checkEventUnchanged(t, tree.events, updated)

	// A draft can move to another active layout, in another hall: the hall follows the layout.
	otherHall := addHall(t, tree.halls, tree.hall.VenueID, "Second Hall")
	other := addLayout(t, tree.layouts, otherHall.ID, "Theatre")
	createSection(t, sectionTree{layoutTree: tree.layoutTree, sections: tree.sections, layout: other}, floor("Stalls"))
	if _, err := tree.layouts.Activate(t.Context(), other.ID, other.Version); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	moved, err := tree.events.Update(t.Context(), e.ID, 2, func(in *event.EventInput) error {
		in.LayoutID = other.ID
		return nil
	})
	if err != nil || moved.LayoutID != other.ID || moved.HallID != otherHall.ID {
		t.Errorf("move: got %+v, %v; want layout %s in hall %s", moved, err, other.ID, otherHall.ID)
	}
}

func TestEventServiceUpdate_RefusalsStoreNothing(t *testing.T) {
	tree := newEventTree(t)
	e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	submitted := addEvent(t, tree, show(tree.layout.ID, "Cem Adrian", 20))
	setStatus(t, tree, submitted.ID, event.EventSubmitted)
	draftLayout := addLayout(t, tree.layouts, tree.hall.ID, "Basketball")
	rename := func(in *event.EventInput) error { in.Name = "X"; return nil }

	tests := []struct {
		name    string
		id      uuid.UUID
		version int
		change  func(*event.EventInput) error
		want    error
	}{
		{"unknown id", uuid.New(), 1, rename, event.ErrEventNotFound},
		{"other version", e.ID, 2, rename, event.ErrVersionMismatch},
		{"not a draft", submitted.ID, 2, rename, event.ErrEventNotDraft},
		{"into a draft layout", e.ID, 1, func(in *event.EventInput) error { in.LayoutID = draftLayout.ID; return nil },
			event.ErrLayoutNotActive},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tree.events.Update(t.Context(), tt.id, tt.version, tt.change); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}

	_, err := tree.events.Update(t.Context(), e.ID, 1, func(in *event.EventInput) error {
		in.StartsAt = time.Date(2020, 1, 1, 20, 0, 0, 0, time.UTC)
		return nil
	})
	var invalid *event.ValidationError
	if !errors.As(err, &invalid) || invalid.Fields[0].Field != "starts_at" {
		t.Errorf("into the past: got %v, want a field error on starts_at", err)
	}
	checkEventUnchanged(t, tree.events, e)
}

// A draft whose date has passed can still be renamed (its start doesn't change), and a draft
// stays editable when its layout is deactivated: only a new layout is checked.
func TestEventServiceUpdate_ChecksOnlyWhatChanges(t *testing.T) {
	tree := newEventTree(t)
	past, err := eventdb.New(tree.pool).CreateEvent(t.Context(), eventdb.CreateEventParams{
		LayoutID: tree.layout.ID, HallID: tree.hall.ID, Name: "Last year",
		StartsAt: time.Date(2025, 5, 1, 20, 0, 0, 0, time.UTC), EndsAt: time.Date(2025, 5, 1, 23, 0, 0, 0, time.UTC),
		Currency: "TRY",
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	if _, err := tree.layouts.Deactivate(t.Context(), tree.layout.ID, tree.layout.Version); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}

	renamed, err := tree.events.Update(t.Context(), past.ID, 1, func(in *event.EventInput) error {
		in.Name = "Last year (archive)"
		return nil
	})
	if err != nil || renamed.Name != "Last year (archive)" {
		t.Errorf("rename a past draft in a deactivated layout: got %+v, %v; want it renamed", renamed, err)
	}
}

// Ten admins change the same version at once: the row lock lets them in one at a time, and the
// first one's version bump makes every other one a version mismatch.
func TestEventServiceUpdate_ConcurrentUpdatesOfOneVersionHaveOneWinner(t *testing.T) {
	tree := newEventTree(t)
	e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))

	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, errs[i] = tree.events.Update(t.Context(), e.ID, 1, func(in *event.EventInput) error {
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
	if stored, _ := tree.events.Get(t.Context(), e.ID); won != 1 || stored.Version != 2 {
		t.Errorf("%d updates succeeded and the version is %d; want 1 and 2", won, stored.Version)
	}
}

func TestEventServiceDelete(t *testing.T) {
	tree := newEventTree(t)
	draft := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	confirmed := addEvent(t, tree, show(tree.layout.ID, "Cem Adrian", 15))
	setStatus(t, tree, confirmed.ID, event.EventConfirmed)
	announced := addEvent(t, tree, show(tree.layout.ID, "Mor ve Ötesi", 16))
	setStatus(t, tree, announced.ID, event.EventAnnounced)

	if err := tree.events.Delete(t.Context(), draft.ID, 2); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("other version: got %v, want ErrVersionMismatch", err)
	}
	if err := tree.events.Delete(t.Context(), draft.ID, 1); err != nil {
		t.Errorf("draft: %v", err)
	}
	if err := tree.events.Delete(t.Context(), confirmed.ID, 2); err != nil {
		t.Errorf("confirmed (nothing sold yet): %v", err)
	}
	if err := tree.events.Delete(t.Context(), announced.ID, 2); !errors.Is(err, event.ErrEventAnnounced) {
		t.Errorf("announced: got %v, want ErrEventAnnounced", err)
	}
	if err := tree.events.Delete(t.Context(), draft.ID, 1); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("deleted again: got %v, want ErrEventNotFound", err)
	}
}

func TestEventService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tree := newEventTree(t)
	e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	tree.pool.Close() // every query now fails; Close may be called again by the cleanup

	calls := map[string]func() error{
		"Get":    func() error { _, err := tree.events.Get(t.Context(), e.ID); return err },
		"Create": func() error { _, err := tree.events.Create(t.Context(), show(tree.layout.ID, "X", 20)); return err },
		"List":   func() error { _, err := tree.events.List(t.Context(), event.EventDraft, nil, 10); return err },
		"Update": func() error {
			_, err := tree.events.Update(t.Context(), e.ID, 1, func(*event.EventInput) error { return nil })
			return err
		},
		"Delete":   func() error { return tree.events.Delete(t.Context(), e.ID, 1) },
		"Submit":   func() error { _, err := tree.events.Submit(t.Context(), e.ID, 1); return err },
		"Withdraw": func() error { _, err := tree.events.Withdraw(t.Context(), e.ID, 1); return err },
		"Confirm":  func() error { _, err := tree.events.Confirm(t.Context(), e.ID, 1); return err },
		"Decline":  func() error { _, err := tree.events.Decline(t.Context(), e.ID, 1, "No"); return err },
		"Announce": func() error { _, err := tree.events.Announce(t.Context(), e.ID, 1); return err },
		"Cancel":   func() error { _, err := tree.events.Cancel(t.Context(), e.ID, 1); return err },
		"Reschedule": func() error {
			_, err := tree.events.Reschedule(t.Context(), e.ID, 1, func(*event.EventTimes) error { return nil })
			return err
		},
	}
	moduleErrors := []error{
		event.ErrEventNotFound, event.ErrEventNotDraft, event.ErrEventAnnounced, event.ErrLayoutNotActive,
		event.ErrLayoutArchived, event.ErrHallArchived, event.ErrVenueArchived, event.ErrVersionMismatch,
		event.ErrHallSlotTaken, event.ErrEventStarted, event.ErrEventEnded,
	}
	for name, call := range calls {
		err := call()
		var invalid *event.ValidationError
		var notReady *event.AnnounceError
		var refused *event.TransitionError
		if err == nil || errors.As(err, &invalid) || errors.As(err, &refused) || errors.As(err, &notReady) {
			t.Errorf("%s: got %v, want a database error", name, err)
			continue
		}
		for _, moduleErr := range moduleErrors {
			if errors.Is(err, moduleErr) {
				t.Errorf("%s: got %v, want a database error", name, err)
			}
		}
	}
}
