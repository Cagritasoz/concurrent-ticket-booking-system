package event

import (
	"errors"
	"fmt"
	"strings"
	"uuid"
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
