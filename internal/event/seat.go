package event

import (
	"errors"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The seat's errors, and the section error only seat changes return. httpapi turns
// ErrSeatNotFound and ErrSeatRowNotFound into 404 Not Found and the others into 409 Conflict.
var (
	// ErrSeatNotFound: no seat has the requested id.
	ErrSeatNotFound = errors.New("seat not found")
	// ErrSeatRowNotFound: the section has no seat in a row with this label.
	ErrSeatRowNotFound = errors.New("row not found in this section")
	// ErrSectionNotSeated: the section is standing, so it has no seats (only a capacity).
	ErrSectionNotSeated = errors.New("section is standing")
	// ErrSeatPositionTaken: another seat of the section is at one of these positions (the same
	// row and seat position).
	ErrSeatPositionTaken = errors.New("seat position is taken")
	// ErrSeatLabelTaken: another seat of the section has one of these labels (the same row and
	// seat label, ignoring case), which a ticket prints.
	ErrSeatLabelTaken = errors.New("seat label is taken")
)

// SeatType is what kind of place a seat is, shown on the seat map and used by tier rules (which
// tiers may sell accessible seats, M1 step 9).
type SeatType string

const (
	SeatStandard   SeatType = "standard"   // an ordinary seat
	SeatWheelchair SeatType = "wheelchair" // a space for a wheelchair user, often without a fixed seat
	SeatCompanion  SeatType = "companion"  // next to a wheelchair space, for a companion
)

// Seat is one place in a seated section: row "A", seat "12". It has no status: it is part of its
// layout's definition, changed only while the layout is a draft, like its section. What changes
// per event (the tier, held, killed, sold) is on the event's tickets (M1 step 9). Like Section, it
// is filled from its table's row by toSeat.
type Seat struct {
	ID        uuid.UUID
	SectionID uuid.UUID // a seat never moves to another section
	// The labels printed on the ticket, e.g. "AA" and "12A".
	RowLabel  string
	SeatLabel string
	// The order of rows (1 first) and of seats in a row (1 is the leftmost seen from the stage).
	// Labels don't sort reliably, so these give the order; seats side by side have consecutive
	// positions, and gaps are aisles or missing seats.
	RowPosition    int
	SeatPosition   int
	Type           SeatType
	RestrictedView bool
	ViewNote       *string // why the view is restricted, e.g. "Pillar"; only with RestrictedView
	Aisle          bool    // next to an aisle
	Version        int     // as Venue.Version
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// toSeat converts a row of the seats table into a Seat. The physical seat key isn't in Seat yet:
// nothing outside the database uses it before layout copies (M1 step 11).
func toSeat(row eventdb.Seat) Seat {
	return Seat{
		ID:             row.ID,
		SectionID:      row.SectionID,
		RowLabel:       row.RowLabel,
		SeatLabel:      row.SeatLabel,
		RowPosition:    int(row.RowPosition),
		SeatPosition:   int(row.SeatPosition),
		Type:           SeatType(row.Type), // the table's CHECK allows only our three values
		RestrictedView: row.RestrictedView,
		ViewNote:       row.ViewNote,
		Aisle:          row.Aisle,
		Version:        int(row.Version),
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
}
