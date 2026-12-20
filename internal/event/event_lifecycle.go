package event

import "fmt"

// EventAction is one step of an event's lifecycle: what the organizer or the venue asks for.
// Each moves the event from some statuses to one other (see transitions).
type EventAction string

const (
	// EventSubmit sends a draft to the venue, asking for its date and layout; it takes the
	// hall's time slot.
	EventSubmit EventAction = "submit"
	// EventConfirm is the venue agreeing; the layout is frozen from here.
	EventConfirm EventAction = "confirm"
	// EventDecline is the venue saying no, with a reason; the event is a draft again and frees
	// the slot.
	EventDecline EventAction = "decline"
	// EventWithdraw is the organizer taking the request back, before or after the venue agreed;
	// the event is a draft again and frees the slot.
	EventWithdraw EventAction = "withdraw"
	// EventAnnounce makes a confirmed event public.
	EventAnnounce EventAction = "announce"
	// EventReschedule changes an announced event's times; it stays announced.
	EventReschedule EventAction = "reschedule"
	// EventCancel calls off an announced event: it won't happen, frees the slot, and its tickets
	// are refunded (M7). It is final.
	EventCancel EventAction = "cancel"
)

// transition is a row of the table: the statuses an action starts from, and where it leads.
type transition struct {
	from []EventStatus
	to   EventStatus
}

// transitions is the event's state machine, all of it in one place (migration 7 and decision
// "Event lifecycle"):
//
//	draft --submit--> submitted --confirm--> confirmed --announce--> announced --reschedule--> announced
//	announced --cancel--> cancelled
//	draft <--decline-- submitted
//	draft <--withdraw-- submitted, confirmed
//
// Anything not in it is refused, e.g. announcing a draft (the venue hasn't agreed) or anything
// once cancelled: cancelled is final.
//
// The table only says what is allowed. Each action's query sets the status with compare and set
// (WHERE status = the from status and version = the expected one), so two requests at the same
// moment can't both act on the same status; the table's CHECKs keep the times in line.
var transitions = map[EventAction]transition{
	EventSubmit:     {from: []EventStatus{EventDraft}, to: EventSubmitted},
	EventConfirm:    {from: []EventStatus{EventSubmitted}, to: EventConfirmed},
	EventDecline:    {from: []EventStatus{EventSubmitted}, to: EventDraft},
	EventWithdraw:   {from: []EventStatus{EventSubmitted, EventConfirmed}, to: EventDraft},
	EventAnnounce:   {from: []EventStatus{EventConfirmed}, to: EventAnnounced},
	EventReschedule: {from: []EventStatus{EventAnnounced}, to: EventAnnounced},
	EventCancel:     {from: []EventStatus{EventAnnounced}, to: EventCancelled},
}

// TransitionError is an action the event's status doesn't allow, e.g. submitting an event that
// is already confirmed. httpapi turns it into 409 Conflict.
type TransitionError struct {
	Action EventAction
	From   EventStatus
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("can't %s an event with status %s", e.Action, e.From)
}

// nextStatus returns the status the action moves an event in status from to, or a
// *TransitionError if the table doesn't allow it. It is plain Go, without the database: the
// services call it with the event locked, before the action's query.
func nextStatus(from EventStatus, action EventAction) (EventStatus, error) {
	t, ok := transitions[action]
	if !ok {
		return "", fmt.Errorf("unknown event action %q", action) // a programming error, not a request's
	}
	for _, s := range t.from {
		if s == from {
			return t.to, nil
		}
	}
	return "", &TransitionError{Action: action, From: from}
}
