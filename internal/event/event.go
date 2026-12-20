package event

import (
	"errors"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The event's errors. httpapi turns ErrEventNotFound into 404 Not Found and the others into 409
// Conflict.
var (
	// ErrEventNotFound: no event has the requested id.
	ErrEventNotFound = errors.New("event not found")
	// ErrEventNotDraft: the event isn't a draft, and these changes are for drafts only. Changing a
	// submitted or confirmed event (back to submitted) and rescheduling an announced one are the
	// lifecycle's (M1 steps 10 and 11).
	ErrEventNotDraft = errors.New("event is not a draft")
	// ErrEventAnnounced: the event has been announced (or announced and then cancelled), so it may
	// have sold tickets and stays for history: it can't be deleted, only cancelled (M1 step 11).
	ErrEventAnnounced = errors.New("event is announced")
)

// EventStatus is where an event is in its life (migration 7 and 10 · System flows):
//
//	draft -> submitted -> confirmed -> announced -> cancelled
//
// A draft is prepared by its organizer, private, and doesn't take the hall's time slot; the
// venue is then asked for the date and layout (submitted), agrees (confirmed: the layout is now
// frozen), and the organizer makes it public (announced). Events are created and changed as drafts
// (M1 step 8); the steps between statuses are the lifecycle's (event_lifecycle.go).
type EventStatus string

const (
	EventDraft     EventStatus = "draft"
	EventSubmitted EventStatus = "submitted"
	EventConfirmed EventStatus = "confirmed"
	EventAnnounced EventStatus = "announced"
	EventCancelled EventStatus = "cancelled"
)

// Event is one dated occurrence in one layout of a hall: a concert on a date, one showing of a
// film. Times are instants, always in UTC here (see toEvent); clients show them in the venue's
// time zone. Like Layout, it is filled from its table's row by toEvent.
type Event struct {
	ID       uuid.UUID
	LayoutID uuid.UUID
	HallID   uuid.UUID // the layout's hall, stored so the hall's events can't overlap
	SeriesID *uuid.UUID
	Name     string
	// What customers see, e.g. the line-up.
	Description *string
	// The show, as customers see it.
	StartsAt time.Time
	EndsAt   time.Time
	// When the doors open, if it is announced.
	DoorsOpenAt *time.Time
	// How long the event needs the hall, if longer than the show: setting up before, clearing
	// after. Two events of a hall can't need it at the same time (once submitted).
	HallReservedFrom  *time.Time
	HallReservedUntil *time.Time
	// When single-ticket sales open (nil: once announced) and close (nil: at the start).
	OnSaleAt  *time.Time
	OffSaleAt *time.Time
	// ISO 4217, e.g. TRY: every price of the event is in it.
	Currency string
	// At most this many single tickets per customer; nil for no limit.
	PerCustomerLimit *int
	Status           EventStatus
	// When each step of the lifecycle happened; nil until it has.
	SubmittedAt   *time.Time
	ConfirmedAt   *time.Time
	AnnouncedAt   *time.Time
	CancelledAt   *time.Time
	DeclineReason *string
	RescheduledAt *time.Time
	Version       int // as Venue.Version
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// toEvent converts a row of the events table into an Event. pgx returns a timestamptz in the
// server's local time zone (time.Local), not in UTC: the same instant, written another way. Every
// time is turned into UTC here, so an Event looks the same whatever machine it was read on, and
// an event compares equal to the input it was stored from (see EventInput.clean).
func toEvent(row eventdb.Event) Event {
	e := Event{
		ID:                row.ID,
		LayoutID:          row.LayoutID,
		HallID:            row.HallID,
		SeriesID:          row.SeriesID,
		Name:              row.Name,
		Description:       row.Description,
		StartsAt:          row.StartsAt.UTC(),
		EndsAt:            row.EndsAt.UTC(),
		DoorsOpenAt:       utcPtr(row.DoorsOpenAt),
		HallReservedFrom:  utcPtr(row.HallReservedFrom),
		HallReservedUntil: utcPtr(row.HallReservedUntil),
		OnSaleAt:          utcPtr(row.OnSaleAt),
		OffSaleAt:         utcPtr(row.OffSaleAt),
		Currency:          row.Currency,
		Status:            EventStatus(row.Status), // the table's CHECK allows only our five values
		SubmittedAt:       utcPtr(row.SubmittedAt),
		ConfirmedAt:       utcPtr(row.ConfirmedAt),
		AnnouncedAt:       utcPtr(row.AnnouncedAt),
		CancelledAt:       utcPtr(row.CancelledAt),
		DeclineReason:     row.DeclineReason,
		RescheduledAt:     utcPtr(row.RescheduledAt),
		Version:           int(row.Version),
		CreatedAt:         row.CreatedAt.UTC(),
		UpdatedAt:         row.UpdatedAt.UTC(),
	}
	if row.PerCustomerLimit != nil {
		e.PerCustomerLimit = new(int(*row.PerCustomerLimit)) // int32 → int always fits
	}
	return e
}

// utcPtr returns an optional time in UTC.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return new(t.UTC())
}
