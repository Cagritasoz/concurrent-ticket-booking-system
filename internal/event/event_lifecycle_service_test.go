package event_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// The event lifecycle through the service (M1 step 10): each step moves the status, sets its
// time and bumps the version; what isn't allowed is a *TransitionError and stores nothing.

// checkRefused fails the test unless err is the *TransitionError of action from status.
func checkRefused(t *testing.T, err error, action event.EventAction, from event.EventStatus) {
	t.Helper()
	var refused *event.TransitionError
	if !errors.As(err, &refused) || refused.Action != action || refused.From != from {
		t.Errorf("%s from %s: got %v, want a *TransitionError", action, from, err)
	}
}

// getEvent reads the event again, for its current version and status.
func getEvent(t *testing.T, tree eventTree, id uuid.UUID) event.Event {
	t.Helper()
	e, err := tree.events.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("Get event: %v", err)
	}
	return e
}

func TestEventServiceSubmit_SendsADraftToTheVenue(t *testing.T) {
	tree := newEventTree(t)
	e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	// An earlier decline's reason, which the next submit clears.
	if _, err := tree.pool.Exec(t.Context(), "UPDATE events SET decline_reason = 'Booked' WHERE id = $1", e.ID); err != nil {
		t.Fatalf("set decline reason: %v", err)
	}

	got, err := tree.events.Submit(t.Context(), e.ID, 1)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if got.Status != event.EventSubmitted || got.Version != 2 || got.SubmittedAt == nil || got.DeclineReason != nil {
		t.Errorf("Submit: got %+v; want submitted, version 2, submitted_at set, no decline reason", got)
	}
	if !getEvent(t, tree, e.ID).UpdatedAt.Equal(got.UpdatedAt) {
		t.Errorf("Submit returned another row than the stored one")
	}
}

func TestEventServiceSubmit_TakesTheHallsSlot(t *testing.T) {
	tree := newEventTree(t)
	first := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	sameEvening := addEvent(t, tree, show(tree.layout.ID, "Cem Adrian", 14))
	nextDay := addEvent(t, tree, show(tree.layout.ID, "Mor ve Ötesi", 15))
	if _, err := tree.events.Submit(t.Context(), first.ID, 1); err != nil {
		t.Fatalf("Submit first: %v", err)
	}

	if _, err := tree.events.Submit(t.Context(), sameEvening.ID, 1); !errors.Is(err, event.ErrHallSlotTaken) {
		t.Errorf("submit for a held evening: got %v, want ErrHallSlotTaken", err)
	}
	checkEventUnchanged(t, tree.events, sameEvening)
	if _, err := tree.events.Submit(t.Context(), nextDay.ID, 1); err != nil {
		t.Errorf("submit for a free evening: %v", err)
	}

	// Withdrawn, the first frees the evening.
	if _, err := tree.events.Withdraw(t.Context(), first.ID, 2); err != nil {
		t.Fatalf("Withdraw first: %v", err)
	}
	if _, err := tree.events.Submit(t.Context(), sameEvening.ID, 1); err != nil {
		t.Errorf("submit once the evening is free again: %v", err)
	}
}

func TestEventServiceSubmit_RefusalsStoreNothing(t *testing.T) {
	tree := newEventTree(t)
	draft := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	started := eventWith(t, tree, event.EventDraft, true, 3)
	started = getEvent(t, tree, started.ID)

	if _, err := tree.events.Submit(t.Context(), uuid.New(), 1); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("unknown event: got %v, want ErrEventNotFound", err)
	}
	if _, err := tree.events.Submit(t.Context(), draft.ID, 2); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("stale version: got %v, want ErrVersionMismatch", err)
	}
	if _, err := tree.events.Submit(t.Context(), started.ID, 1); !errors.Is(err, event.ErrEventStarted) {
		t.Errorf("started event: got %v, want ErrEventStarted", err)
	}
	checkEventUnchanged(t, tree.events, started)
	for i, status := range []event.EventStatus{event.EventSubmitted, event.EventConfirmed, event.EventAnnounced, event.EventCancelled} {
		e := eventWith(t, tree, status, false, 20+i) // a day of its own, so no slot is shared
		_, err := tree.events.Submit(t.Context(), e.ID, 2)
		checkRefused(t, err, event.EventSubmit, status)
	}

	// The layout must be active, as for a new event: a draft in a layout set back to draft can't be
	// submitted until the layout is activated again.
	if _, err := tree.pool.Exec(t.Context(), "UPDATE layouts SET status = 'draft', version = version + 1 WHERE id = $1",
		tree.layout.ID); err != nil {
		t.Fatalf("deactivate layout: %v", err)
	}
	if _, err := tree.events.Submit(t.Context(), draft.ID, 1); !errors.Is(err, event.ErrLayoutNotActive) {
		t.Errorf("draft layout: got %v, want ErrLayoutNotActive", err)
	}
	checkEventUnchanged(t, tree.events, draft)
}

// Two submits for one evening at the same moment: the second waits for the first's transaction
// (the exclusion constraint's check), and is refused once it commits.
func TestEventServiceSubmit_TwoSubmitsForOneSlotHaveOneWinner(t *testing.T) {
	tree := newEventTree(t)
	first := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	second := addEvent(t, tree, show(tree.layout.ID, "Cem Adrian", 14))
	ctx := t.Context()

	tx, err := tree.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE events SET status = 'submitted', submitted_at = now(), version = version + 1
		WHERE id = $1`, first.ID); err != nil {
		t.Fatalf("submit first: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := tree.events.Submit(ctx, second.ID, 1)
		done <- err
	}()
	waitForALockWait(t, tree.pool)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrHallSlotTaken) {
		t.Errorf("second submit: got %v, want ErrHallSlotTaken", err)
	}
	checkEventUnchanged(t, tree.events, second)
}

// A deactivation of the layout in progress: the submit waits for the layout's lock, and is then
// refused, as a new event would be.
func TestEventServiceSubmit_WaitsForADeactivationInProgressAndIsRefused(t *testing.T) {
	tree := newEventTree(t)
	e := addEvent(t, tree, show(tree.layout.ID, "Duman", 14))
	ctx := t.Context()

	deactivation, err := tree.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = deactivation.Rollback(ctx) }()
	if _, err := deactivation.Exec(ctx,
		"UPDATE layouts SET status = 'draft', version = version + 1 WHERE id = $1", tree.layout.ID); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := tree.events.Submit(ctx, e.ID, 1)
		done <- err
	}()
	waitForALockWait(t, tree.pool)
	if err := deactivation.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrLayoutNotActive) {
		t.Errorf("submit after the deactivation: got %v, want ErrLayoutNotActive", err)
	}
	checkEventUnchanged(t, tree.events, e)
}

func TestEventServiceWithdraw_BackToDraft(t *testing.T) {
	tree := newEventTree(t)
	for i, status := range []event.EventStatus{event.EventSubmitted, event.EventConfirmed} {
		e := eventWith(t, tree, status, false, 14+i)
		got, err := tree.events.Withdraw(t.Context(), e.ID, 2)
		if err != nil {
			t.Fatalf("Withdraw from %s: %v", status, err)
		}
		if got.Status != event.EventDraft || got.Version != 3 || got.SubmittedAt != nil || got.ConfirmedAt != nil {
			t.Errorf("Withdraw from %s: got %+v; want a draft, version 3, no submitted_at or confirmed_at", status, got)
		}
	}
}

func TestEventServiceWithdraw_RefusalsStoreNothing(t *testing.T) {
	tree := newEventTree(t)
	submitted := eventWith(t, tree, event.EventSubmitted, false, 14)

	if _, err := tree.events.Withdraw(t.Context(), uuid.New(), 1); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("unknown event: got %v, want ErrEventNotFound", err)
	}
	if _, err := tree.events.Withdraw(t.Context(), submitted.ID, 1); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("stale version: got %v, want ErrVersionMismatch", err)
	}
	if got := getEvent(t, tree, submitted.ID); got.Status != event.EventSubmitted || got.Version != 2 {
		t.Errorf("after a stale withdraw: got %s v%d, want submitted v2", got.Status, got.Version)
	}

	draft := addEvent(t, tree, show(tree.layout.ID, "Draft", 15))
	_, err := tree.events.Withdraw(t.Context(), draft.ID, 1)
	checkRefused(t, err, event.EventWithdraw, event.EventDraft)
	checkEventUnchanged(t, tree.events, draft)
	for i, status := range []event.EventStatus{event.EventAnnounced, event.EventCancelled} {
		e := eventWith(t, tree, status, false, 16+i)
		_, err := tree.events.Withdraw(t.Context(), e.ID, 2)
		checkRefused(t, err, event.EventWithdraw, status)
	}
}
