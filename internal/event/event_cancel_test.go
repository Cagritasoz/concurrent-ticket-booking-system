package event_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// Cancelling (M1 step 11): an announced event is called off, for good, and frees its slot.

func TestEventServiceCancel_CallsOffAnAnnouncedEvent(t *testing.T) {
	tree := newEventTree(t)
	e := eventWith(t, tree, event.EventAnnounced, false, 14)

	got, err := tree.events.Cancel(t.Context(), e.ID, 2)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if got.Status != event.EventCancelled || got.Version != 3 || got.CancelledAt == nil || got.AnnouncedAt == nil {
		t.Errorf("Cancel: got %+v; want cancelled, version 3, with announced_at and cancelled_at", got)
	}
	// The slot is free: another event can be submitted for the evening.
	other := addEvent(t, tree, show(tree.layout.ID, "Cem Adrian", 14))
	if _, err := tree.events.Submit(t.Context(), other.ID, 1); err != nil {
		t.Errorf("submit for the cancelled event's evening: %v", err)
	}
	// Cancelled is final: nothing moves it again.
	if _, err := tree.events.Reschedule(t.Context(), e.ID, 3, moveTo(20)); err == nil {
		t.Errorf("reschedule a cancelled event: allowed, want refused")
	}
	checkRefused(t, func() error { _, err := tree.events.Cancel(t.Context(), e.ID, 3); return err }(),
		event.EventCancel, event.EventCancelled)
}

// An event that has started but not ended can be called off, e.g. a show stopped halfway.
func TestEventServiceCancel_AStartedEventUntilItEnds(t *testing.T) {
	tree := newEventTree(t)
	now := time.Now()
	row, err := eventdb.New(tree.pool).CreateEvent(t.Context(), eventdb.CreateEventParams{
		LayoutID: tree.layout.ID, HallID: tree.hall.ID, Name: "On stage now",
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(2 * time.Hour), Currency: "TRY",
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	setStatus(t, tree, row.ID, event.EventAnnounced)

	if got, err := tree.events.Cancel(t.Context(), row.ID, 2); err != nil || got.Status != event.EventCancelled {
		t.Errorf("cancel a show in progress: got %v, %v; want cancelled", got.Status, err)
	}
}

func TestEventServiceCancel_RefusalsStoreNothing(t *testing.T) {
	tree := newEventTree(t)

	for i, status := range []event.EventStatus{event.EventDraft, event.EventSubmitted, event.EventConfirmed, event.EventCancelled} {
		e := getEvent(t, tree, eventWith(t, tree, status, false, 1+i).ID)
		_, err := tree.events.Cancel(t.Context(), e.ID, e.Version)
		checkRefused(t, err, event.EventCancel, status)
		checkEventUnchanged(t, tree.events, e)
	}

	announced := getEvent(t, tree, eventWith(t, tree, event.EventAnnounced, false, 10).ID)
	if _, err := tree.events.Cancel(t.Context(), announced.ID, announced.Version-1); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("old version: got %v, want ErrVersionMismatch", err)
	}
	checkEventUnchanged(t, tree.events, announced)

	ended := getEvent(t, tree, eventWith(t, tree, event.EventAnnounced, true, 3).ID)
	if _, err := tree.events.Cancel(t.Context(), ended.ID, ended.Version); !errors.Is(err, event.ErrEventEnded) {
		t.Errorf("event that has ended: got %v, want ErrEventEnded", err)
	}
	checkEventUnchanged(t, tree.events, ended)
}

// A cancel and a reschedule of the same version at once: one is stored, the other sees the new
// version.
func TestEventService_CancelAndRescheduleAtOnceHaveOneWinner(t *testing.T) {
	tree := newEventTree(t)
	e := eventWith(t, tree, event.EventAnnounced, false, 14)

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, step := range []func() error{
		func() error { _, err := tree.events.Cancel(t.Context(), e.ID, 2); return err },
		func() error { _, err := tree.events.Reschedule(t.Context(), e.ID, 2, moveTo(20)); return err },
	} {
		wg.Go(func() { errs <- step() })
	}
	wg.Wait()
	close(errs)
	var won, lost int
	for err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, event.ErrVersionMismatch):
			lost++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if won != 1 || lost != 1 {
		t.Errorf("got %d winners and %d version mismatches, want 1 and 1", won, lost)
	}
	if got := getEvent(t, tree, e.ID); got.Version != 3 {
		t.Errorf("version: got %d, want 3 (one step stored)", got.Version)
	}
}
