package event

import (
	"errors"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The errors of the events a pass covers. httpapi turns ErrPassEventNotFound into 404 Not Found
// and the others into 409 Conflict. An event or tier that can't be the pass's (unknown, of another
// series, currency or kind) is a *ValidationError on event_id or tier_id.
var (
	// ErrPassEventNotFound: the pass doesn't cover the event.
	ErrPassEventNotFound = errors.New("the pass doesn't cover this event")
	// ErrPassCoversEvent: the pass already covers the event; change its tier instead.
	ErrPassCoversEvent = errors.New("the pass already covers this event")
	// ErrTierNotSoldViaPasses: the tier is sold only as single tickets (sold_via single), so it
	// can't be a pass's tier until it is made pass_only or shared.
	ErrTierNotSoldViaPasses = errors.New("tier is not sold through passes")
	// ErrPassLayoutMismatch: a same_seat pass keeps one seat for all its events, so they must all
	// be in one layout.
	ErrPassLayoutMismatch = errors.New("a same_seat pass's events are in one layout")
	// ErrEventCancelled: a cancelled event sells nothing, so a pass can't cover it or change its
	// tier there.
	ErrEventCancelled = errors.New("event is cancelled")
)

// What passes block elsewhere. A pass's event, its tier and the pass's currency are held in place
// by migration 15's foreign keys; these errors say so instead of a constraint's name. httpapi turns
// them into 409 Conflict.
var (
	// ErrEventHasPasses: a pass covers the event, so it can't be deleted, leave its series or change
	// its currency: the pass would lose a day, or sell it in another currency.
	ErrEventHasPasses = errors.New("passes cover the event")
	// ErrEventInSameSeatPass: a same_seat pass covers the event, so it can't move to another
	// layout: the pass's seat is the same in every event.
	ErrEventInSameSeatPass = errors.New("a same_seat pass covers the event")
	// ErrTierInPass: a pass takes tickets from the tier, so it can't be deleted.
	ErrTierInPass = errors.New("a pass takes tickets from the tier")
	// ErrPassHasEvents: the pass covers events, which are sold in its currency, so the currency
	// can't change.
	ErrPassHasEvents = errors.New("pass covers events")
	// ErrPassHasPrices: the pass's price options are amounts in its currency, so it can't change.
	ErrPassHasPrices = errors.New("pass has prices")
)

// PassEvent is one event a pass covers and the tier of that event its ticket comes from: a 3-day
// pass has three. It has no id of its own; the pass and the event name it.
type PassEvent struct {
	PassID    uuid.UUID
	EventID   uuid.UUID // an event of the pass's series, in its currency
	TierID    uuid.UUID // a tier of that event, of the pass's kind, sold through passes
	Version   int       // as Venue.Version
	CreatedAt time.Time
	UpdatedAt time.Time
}

// toPassEvent converts a row of the pass_events table into a PassEvent. The row's copies of the
// pass's series, currency and kind and the tier's sold_via only serve the foreign keys.
func toPassEvent(row eventdb.PassEvent) PassEvent {
	return PassEvent{
		PassID: row.PassID, EventID: row.EventID, TierID: row.TierID, Version: int(row.Version),
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// PassEventInput is what an admin sends to add an event to a pass. Only the tier changes
// afterwards: another event is another row.
type PassEventInput struct {
	EventID uuid.UUID
	TierID  uuid.UUID
}

// clean returns a *ValidationError naming each id left out.
func (in PassEventInput) clean() error {
	var problems fieldErrors
	if in.EventID == uuid.Nil() {
		problems.add("event_id", "is required")
	}
	if in.TierID == uuid.Nil() {
		problems.add("tier_id", "is required")
	}
	if len(problems) > 0 {
		return &ValidationError{Fields: problems}
	}
	return nil
}
