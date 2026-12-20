package event

// In package event itself, like venue_input_test.go: nextStatus is unexported, and the state
// machine is plain Go, so these tests need no database.

import (
	"errors"
	"testing"
)

// TestNextStatus checks every action from every status: the whole table, written out once more
// by hand, so a changed row fails here.
func TestNextStatus(t *testing.T) {
	statuses := []EventStatus{EventDraft, EventSubmitted, EventConfirmed, EventAnnounced, EventCancelled}
	allowed := map[EventAction]map[EventStatus]EventStatus{
		EventSubmit:     {EventDraft: EventSubmitted},
		EventConfirm:    {EventSubmitted: EventConfirmed},
		EventDecline:    {EventSubmitted: EventDraft},
		EventWithdraw:   {EventSubmitted: EventDraft, EventConfirmed: EventDraft},
		EventAnnounce:   {EventConfirmed: EventAnnounced},
		EventReschedule: {EventAnnounced: EventAnnounced},
		EventCancel:     {EventAnnounced: EventCancelled},
	}
	if len(allowed) != len(transitions) {
		t.Fatalf("the table has %d actions, this test %d", len(transitions), len(allowed))
	}

	for action, moves := range allowed {
		for _, from := range statuses {
			got, err := nextStatus(from, action)
			want, ok := moves[from]
			if ok {
				if err != nil || got != want {
					t.Errorf("%s from %s: got %q, %v; want %q", action, from, got, err, want)
				}
				continue
			}
			var refused *TransitionError
			if !errors.As(err, &refused) || refused.Action != action || refused.From != from || got != "" {
				t.Errorf("%s from %s: got %q, %v; want a *TransitionError", action, from, got, err)
			}
		}
	}
}

func TestNextStatus_CancelledIsFinal(t *testing.T) {
	for action := range transitions {
		if _, err := nextStatus(EventCancelled, action); err == nil {
			t.Errorf("%s from cancelled: allowed, want refused", action)
		}
	}
}

func TestTransitionError_SaysWhatAndWhy(t *testing.T) {
	err := &TransitionError{Action: EventSubmit, From: EventConfirmed}
	if got, want := err.Error(), "can't submit an event with status confirmed"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNextStatus_UnknownAction(t *testing.T) {
	_, err := nextStatus(EventDraft, "publish")
	var refused *TransitionError
	if err == nil || errors.As(err, &refused) {
		t.Errorf("got %v, want a plain error (a programming error, not a refusal)", err)
	}
}
