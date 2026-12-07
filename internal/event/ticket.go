package event

import (
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// MaxTicketsPerRequest is the most seats (tickets) one request may put in, or take out of, a
// tier, so that one
// statement stays short enough to hold the event's lock briefly. A stadium is given its seats in
// a few requests, a block or a ring at a time.
const MaxTicketsPerRequest = 50_000

// ErrTierNotSeated: seats were sent to a standing tier, which is given places, not seats. httpapi
// turns it into 409 Conflict.
var ErrTierNotSeated = errors.New("tier is not seated")

// SeatSelection names seats of the event's layout two ways, which add up: every seat of
// SectionIDs, and the single seats SeatIDs. A seat named both ways counts once.
type SeatSelection struct {
	SectionIDs []uuid.UUID
	SeatIDs    []uuid.UUID
}

// AddedSeats is what putting seats in a tier did: how many tickets it created, and how many it
// moved from other tiers (only with move).
type AddedSeats struct {
	Created int
	Moved   int
}

// TooManyTicketsError: the selection names more than MaxTicketsPerRequest seats. httpapi turns it
// into 400 Bad Request.
type TooManyTicketsError struct {
	Seats int // how many the selection names
}

func (e *TooManyTicketsError) Error() string {
	return fmt.Sprintf("%d seats in one request; at most %d", e.Seats, MaxTicketsPerRequest)
}

// SeatsInOtherTiersError: some selected seats already are in another tier of the event, and the
// request didn't say to move them. Nothing was changed. httpapi turns it into 409 Conflict,
// naming the first of them.
type SeatsInOtherTiersError struct {
	Seats []string // the first few, e.g. "Block 101 A-1 (Stalls)", in seat-map order
	Total int      // how many there are in all
}

// maxNamedConflicts is how many seats a SeatsInOtherTiersError names.
const maxNamedConflicts = 10

func (e *SeatsInOtherTiersError) Error() string {
	more := ""
	if e.Total > len(e.Seats) {
		more = fmt.Sprintf(" and %d more", e.Total-len(e.Seats))
	}
	return fmt.Sprintf("%d seats are in other tiers: %s%s", e.Total, strings.Join(e.Seats, ", "), more)
}

// Tiers sold as whole sections (SoldAsSection: boxes, tables) are given, and give back, whole
// sections only, and a section sold whole has all its tickets of the event in that one tier.

// SplitSectionsError: after the change, a section sold whole would share its tickets with
// another tier (a seat tier took a seat of a table, or a table tier took a section other tiers
// have seats or places in). Nothing was changed. httpapi turns it into 409 Conflict.
type SplitSectionsError struct {
	Sections []string // the first few, e.g. "Table 7 (Gala table, Stalls)", in the layout's order
	Total    int      // how many there are in all
}

func (e *SplitSectionsError) Error() string {
	more := ""
	if e.Total > len(e.Sections) {
		more = fmt.Sprintf(" and %d more", e.Total-len(e.Sections))
	}
	return fmt.Sprintf("a section sold whole can't be shared with another tier: %s%s",
		strings.Join(e.Sections, ", "), more)
}

// maxNamedIDs is how many unusable ids a field error names.
const maxNamedIDs = 10

// idsProblem is the message of a field error about ids that can't be used, naming the first few.
func idsProblem(what string, ids []uuid.UUID) string {
	var named []string
	for _, id := range ids[:min(len(ids), maxNamedIDs)] {
		named = append(named, id.String())
	}
	msg := what + ": " + strings.Join(named, ", ")
	if len(ids) > len(named) {
		msg += fmt.Sprintf(" and %d more", len(ids)-len(named))
	}
	return msg
}

// Standing tickets: a standing tier is given places in standing sections, one ticket per place.

var (
	// ErrTierNotStanding: places were sent to a seated tier, which is given seats. httpapi turns
	// it into 409 Conflict.
	ErrTierNotStanding = errors.New("tier is not standing")
	// ErrSectionNotStanding: places were asked of a seated section, which has seats instead.
	// httpapi turns it into 409 Conflict.
	ErrSectionNotStanding = errors.New("section is not standing")
)

// PlacesChange is what setting a tier's places in a section did: the number it has now, and how
// many tickets that created or deleted.
type PlacesChange struct {
	Places  int
	Created int
	Deleted int
}

// TierPlaces is how many places a standing tier has in one standing section, with the section's
// capacity, which all the event's tiers share.
type TierPlaces struct {
	SectionID   uuid.UUID
	SectionName string
	Capacity    int
	Places      int
}

// TooManyPlacesError: the request would create or delete more than MaxTicketsPerRequest places at
// once. httpapi turns it into 400 Bad Request.
type TooManyPlacesError struct {
	Places int // how many it would create or delete
}

func (e *TooManyPlacesError) Error() string {
	return fmt.Sprintf("%d places in one request; at most %d", e.Places, MaxTicketsPerRequest)
}

// OverCapacityError: the places of all the event's tiers in the section would be more than it
// holds. Nothing was changed. httpapi turns it into 409 Conflict.
type OverCapacityError struct {
	Section  string // its name
	Capacity int
	Taken    int // the places other tiers of the event have in it
}

func (e *OverCapacityError) Error() string {
	return fmt.Sprintf("%s holds %d: other tiers have %d places in it, so this tier can have at most %d",
		e.Section, e.Capacity, e.Taken, max(e.Capacity-e.Taken, 0))
}

// What tickets block elsewhere. A ticket names its event's section and seat, so the venue tree
// under a draft event's tickets can't be deleted from under them, and the event can't move to
// another layout while they are in this one. httpapi turns these into 409 Conflict.
var (
	// ErrSectionHasTickets: a section with tickets of an event can't be deleted; take its seats or
	// places out of the tiers first.
	ErrSectionHasTickets = errors.New("section has tickets")
	// ErrSeatHasTickets: a seat with a ticket of an event can't be deleted, alone or with its row;
	// take it out of its tier first.
	ErrSeatHasTickets = errors.New("seat has tickets")
	// ErrEventHasTickets: an event with tickets can't move to another layout, since they are in
	// this one's sections; take them out of its tiers first.
	ErrEventHasTickets = errors.New("event has tickets")
)

// ticketsUse reports whether err is a delete refused because a ticket uses the row: its section
// (tickets_section_id_fkey) or its seat (tickets_seat_id_fkey). Deleting a section deletes its
// seats too (ON DELETE CASCADE), so either can be the one Postgres names. The foreign key is the
// check: Postgres locks the rows it checks, so a ticket created at the same time can't slip past.
func ticketsUse(err error) bool {
	return postgres.IsForeignKeyViolation(err, "tickets_section_id_fkey") ||
		postgres.IsForeignKeyViolation(err, "tickets_seat_id_fkey")
}
