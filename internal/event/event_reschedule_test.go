package event_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// Rescheduling (M1 step 10): an announced event gets new times and stays announced.

// moveTo is a reschedule to the same hours on another day of March 2027.
func moveTo(day int) func(*event.EventTimes) error {
	return func(t *event.EventTimes) error {
		t.StartsAt, t.EndsAt = march(day), march(day).Add(3*time.Hour)
		return nil
	}
}

// checkInvalid fails the test unless err is a *ValidationError naming exactly these fields.
func checkInvalid(t *testing.T, what string, err error, fields ...string) {
	t.Helper()
	var invalid *event.ValidationError
	if !errors.As(err, &invalid) || len(invalid.Fields) != len(fields) {
		t.Errorf("%s: got %v, want a *ValidationError on %v", what, err, fields)
		return
	}
	for i, f := range invalid.Fields {
		if f.Field != fields[i] {
			t.Errorf("%s: got a problem on %s, want %v", what, f.Field, fields)
		}
	}
}

func TestEventServiceReschedule_MovesAnAnnouncedEvent(t *testing.T) {
	tree := newEventTree(t)
	e := eventWith(t, tree, event.EventAnnounced, false, 14)

	got, err := tree.events.Reschedule(t.Context(), e.ID, 2, moveTo(21))
	if err != nil {
		t.Fatalf("Reschedule: %v", err)
	}
	if got.Status != event.EventAnnounced || got.Version != 3 || got.RescheduledAt == nil ||
		!got.StartsAt.Equal(march(21)) || !got.EndsAt.Equal(march(21).Add(3*time.Hour)) {
		t.Errorf("Reschedule: got %+v; want announced on March 21, version 3, with rescheduled_at", got)
	}

	// The old evening is free, the new one held.
	old := addEvent(t, tree, show(tree.layout.ID, "Old evening", 14))
	if _, err := tree.events.Submit(t.Context(), old.ID, 1); err != nil {
		t.Errorf("submit for the old evening: %v", err)
	}
	same := addEvent(t, tree, show(tree.layout.ID, "New evening", 21))
	if _, err := tree.events.Submit(t.Context(), same.ID, 1); !errors.Is(err, event.ErrHallSlotTaken) {
		t.Errorf("submit for the new evening: got %v, want ErrHallSlotTaken", err)
	}
}

// Times that change nothing store nothing: no new version, no rescheduled_at.
func TestEventServiceReschedule_SameTimesStoreNothing(t *testing.T) {
	tree := newEventTree(t)
	e := eventWith(t, tree, event.EventAnnounced, false, 14)
	announced := getEvent(t, tree, e.ID)

	got, err := tree.events.Reschedule(t.Context(), e.ID, 2, moveTo(14))
	if err != nil || got.Version != 2 || got.RescheduledAt != nil {
		t.Errorf("Reschedule to the same times: got %+v, %v; want the event as it is", got, err)
	}
	checkEventUnchanged(t, tree.events, announced)
}

func TestEventServiceReschedule_RefusalsStoreNothing(t *testing.T) {
	tree := newEventTree(t)
	e := eventWith(t, tree, event.EventAnnounced, false, 14)
	announced := getEvent(t, tree, e.ID)
	eventWith(t, tree, event.EventSubmitted, false, 21) // holds March 21

	if _, err := tree.events.Reschedule(t.Context(), uuid.New(), 1, moveTo(22)); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("unknown event: got %v, want ErrEventNotFound", err)
	}
	if _, err := tree.events.Reschedule(t.Context(), e.ID, 1, moveTo(22)); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("stale version: got %v, want ErrVersionMismatch", err)
	}
	if _, err := tree.events.Reschedule(t.Context(), e.ID, 2, moveTo(21)); !errors.Is(err, event.ErrHallSlotTaken) {
		t.Errorf("an evening another event holds: got %v, want ErrHallSlotTaken", err)
	}
	_, err := tree.events.Reschedule(t.Context(), e.ID, 2, func(t *event.EventTimes) error {
		t.StartsAt = time.Date(2025, 3, 1, 20, 0, 0, 0, time.UTC)
		return nil
	})
	checkInvalid(t, "a start in the past", err, "starts_at")
	_, err = tree.events.Reschedule(t.Context(), e.ID, 2, func(t *event.EventTimes) error {
		t.EndsAt = t.StartsAt.Add(-time.Hour)
		return nil
	})
	checkInvalid(t, "an end before the start", err, "ends_at")
	refusal := errors.New("refused by the caller")
	if _, err := tree.events.Reschedule(t.Context(), e.ID, 2, func(*event.EventTimes) error { return refusal }); !errors.Is(err, refusal) {
		t.Errorf("change's error: got %v, want it returned", err)
	}
	checkEventUnchanged(t, tree.events, announced)

	for i, status := range []event.EventStatus{event.EventSubmitted, event.EventConfirmed, event.EventCancelled} {
		other := eventWith(t, tree, status, false, 23+i)
		_, err := tree.events.Reschedule(t.Context(), other.ID, 2, moveTo(26+i))
		checkRefused(t, err, event.EventReschedule, status)
	}
	draft := addEvent(t, tree, show(tree.layout.ID, "Draft", 15))
	_, err = tree.events.Reschedule(t.Context(), draft.ID, 1, moveTo(16))
	checkRefused(t, err, event.EventReschedule, event.EventDraft)

	started := eventWith(t, tree, event.EventAnnounced, true, 3)
	started = getEvent(t, tree, started.ID)
	if _, err := tree.events.Reschedule(t.Context(), started.ID, started.Version, moveTo(28)); !errors.Is(err, event.ErrEventStarted) {
		t.Errorf("started event: got %v, want ErrEventStarted", err)
	}
	checkEventUnchanged(t, tree.events, started)
}

// Once sales have opened, customers can buy, so on_sale_at stays; off_sale_at can follow the new
// date. Before they open, both can change.
func TestEventServiceReschedule_SalesThatOpenedStay(t *testing.T) {
	tree := newEventTree(t)
	setOnSale := func(id uuid.UUID, at *time.Time) {
		t.Helper()
		if _, err := tree.pool.Exec(t.Context(), "UPDATE events SET on_sale_at = $2 WHERE id = $1", id, at); err != nil {
			t.Fatalf("set on_sale_at: %v", err)
		}
	}
	lastYear := new(time.Date(2025, 12, 1, 10, 0, 0, 0, time.UTC))
	toMarch := func(day int) func(*event.EventTimes) error {
		return func(t *event.EventTimes) error { t.OnSaleAt = new(march(day)); return nil }
	}

	atAnnouncement := eventWith(t, tree, event.EventAnnounced, false, 14) // on_sale_at null
	_, err := tree.events.Reschedule(t.Context(), atAnnouncement.ID, 2, toMarch(1))
	checkInvalid(t, "on_sale_at of an event on sale since its announcement", err, "on_sale_at")

	opened := eventWith(t, tree, event.EventAnnounced, false, 15)
	setOnSale(opened.ID, lastYear)
	_, err = tree.events.Reschedule(t.Context(), opened.ID, 2, func(t *event.EventTimes) error {
		t.OnSaleAt = nil
		return nil
	})
	checkInvalid(t, "clearing on_sale_at once sales opened", err, "on_sale_at")
	got, err := tree.events.Reschedule(t.Context(), opened.ID, 2, func(t *event.EventTimes) error {
		t.OffSaleAt = new(t.StartsAt.Add(-time.Hour))
		return nil
	})
	if err != nil || got.OffSaleAt == nil || !got.OffSaleAt.Equal(march(15).Add(-time.Hour)) {
		t.Errorf("off_sale_at once sales opened: got %+v, %v; want it changed", got, err)
	}

	notYet := eventWith(t, tree, event.EventAnnounced, false, 16)
	setOnSale(notYet.ID, new(march(1)))
	got, err = tree.events.Reschedule(t.Context(), notYet.ID, 2, toMarch(5))
	if err != nil || got.OnSaleAt == nil || !got.OnSaleAt.Equal(march(5)) {
		t.Errorf("on_sale_at before sales open: got %+v, %v; want it changed", got, err)
	}
}

// Two events moved to one evening at the same moment: the second waits for the first's
// transaction (the exclusion constraint's check) and is refused once it commits.
func TestEventServiceReschedule_TwoMovesToOneEveningHaveOneWinner(t *testing.T) {
	tree := newEventTree(t)
	first := eventWith(t, tree, event.EventAnnounced, false, 14)
	second := eventWith(t, tree, event.EventAnnounced, false, 15)
	ctx := t.Context()

	tx, err := tree.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = $2, ends_at = $3, rescheduled_at = now(),
		version = version + 1 WHERE id = $1`, first.ID, march(21), march(21).Add(3*time.Hour)); err != nil {
		t.Fatalf("move first: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := tree.events.Reschedule(ctx, second.ID, 2, moveTo(21))
		done <- err
	}()
	waitForALockWait(t, tree.pool)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrHallSlotTaken) {
		t.Errorf("second move: got %v, want ErrHallSlotTaken", err)
	}
}
