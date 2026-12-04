package event

import (
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The ticket type's errors. httpapi turns ErrTicketTypeNotFound into 404 Not Found and
// ErrTicketTypeNameTaken into 409 Conflict. Changes after announcing are ErrTicketSetupLocked, as
// for tiers.
var (
	// ErrTicketTypeNotFound: no ticket type has the requested id.
	ErrTicketTypeNotFound = errors.New("ticket type not found")
	// ErrTicketTypeNameTaken: another ticket type of the event already has this name, ignoring
	// case.
	ErrTicketTypeNameTaken = errors.New("ticket type name is taken")
)

// Visibility is who can pick a ticket type.
type Visibility string

const (
	VisibilityPublic Visibility = "public" // customers: the usual case
	VisibilityAdmin  Visibility = "admin"  // only admins, never shown to customers: "Comp", staff
)

// TicketType is who a ticket is for in one event, e.g. "Adult" or "Student". The tier is where
// the ticket is; what a type costs in each tier is in the prices. A ticket has no type: the
// customer picks one when booking (M3).
type TicketType struct {
	ID          uuid.UUID
	EventID     uuid.UUID // a ticket type never moves to another event
	Name        string
	Description *string // who qualifies, e.g. "With a valid student ID"; checked at the door
	Visibility  Visibility
	Version     int // as Venue.Version
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// toTicketType converts a row of the ticket_types table into a TicketType.
func toTicketType(row eventdb.TicketType) TicketType {
	return TicketType{
		ID: row.ID, EventID: row.EventID, Name: row.Name, Description: row.Description,
		Visibility: Visibility(row.Visibility), // the CHECK allows only our values
		Version:    int(row.Version), CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// The limits of migration 9's CHECKs.
const (
	maxTicketTypeNameLength        = 100
	maxTicketTypeDescriptionLength = 2000
)

// TicketTypeInput is every field of a ticket type an admin sets, like TierInput for tiers.
type TicketTypeInput struct {
	Name        string
	Description *string
	Visibility  Visibility
}

// input returns the ticket type's values, the starting point of an update, like Tier.input.
func (t TicketType) input() TicketTypeInput {
	return TicketTypeInput{Name: t.Name, Description: t.Description, Visibility: t.Visibility}
}

// clean returns the input as it will be stored, or a *ValidationError listing every broken rule.
func (in TicketTypeInput) clean() (TicketTypeInput, error) {
	var problems fieldErrors

	in.Name = problems.required("name", in.Name, maxTicketTypeNameLength)
	in.Description = problems.optional("description", in.Description, maxTicketTypeDescriptionLength)
	if in.Visibility != VisibilityPublic && in.Visibility != VisibilityAdmin {
		problems.add("visibility", fmt.Sprintf("must be %s or %s", VisibilityPublic, VisibilityAdmin))
	}

	if len(problems) > 0 {
		return TicketTypeInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}
