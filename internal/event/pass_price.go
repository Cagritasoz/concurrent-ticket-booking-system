package event

import (
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The pass price's errors. httpapi turns ErrPassPriceNotFound into 404 Not Found and the others
// into 409 Conflict.
var (
	// ErrPassPriceNotFound: no price option of a pass has the requested id.
	ErrPassPriceNotFound = errors.New("pass price not found")
	// ErrPassPriceNameTaken: another price option of the pass already has this name, ignoring
	// case.
	ErrPassPriceNameTaken = errors.New("pass price name is taken")
	// ErrPassSetupLocked: the pass is announced, or was before it was cancelled, so what it sells
	// (its prices, and the events it covers) no longer changes, like ErrTicketSetupLocked for an
	// event.
	ErrPassSetupLocked = errors.New("pass has been announced")
)

// PassPrice is one price option of a pass: who it is for and what it costs, e.g. "Adult" at
// 1,300.00. A pass has its own options because ticket types belong to one event. The price is set
// by the organizer, never computed from the events' prices, so a pass can be a deal.
type PassPrice struct {
	ID          uuid.UUID
	PassID      uuid.UUID // an option never moves to another pass
	Name        string
	Description *string // who qualifies, e.g. "With a valid student ID"
	Amount      int64   // minor units of the pass's currency, 0 to MaxPriceAmount
	Visibility  Visibility
	Version     int // as Venue.Version
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// toPassPrice converts a row of the pass_prices table into a PassPrice.
func toPassPrice(row eventdb.PassPrice) PassPrice {
	return PassPrice{
		ID: row.ID, PassID: row.PassID, Name: row.Name, Description: row.Description, Amount: row.PriceAmount,
		Visibility: Visibility(row.Visibility), // the CHECK allows only our values
		Version:    int(row.Version), CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// The limits of migration 14's CHECKs.
const (
	maxPassPriceNameLength        = 100
	maxPassPriceDescriptionLength = 2000
)

// PassPriceInput is every field of a price option an admin sets.
type PassPriceInput struct {
	Name        string
	Description *string
	// Required. A pointer, so that a missing amount is an error rather than 0, a free pass.
	Amount     *int64
	Visibility Visibility
}

// input returns the option's values, the starting point of an update.
func (p PassPrice) input() PassPriceInput {
	return PassPriceInput{Name: p.Name, Description: p.Description, Amount: new(p.Amount), Visibility: p.Visibility}
}

// clean returns the input as it will be stored, or a *ValidationError listing every broken rule.
// The amount has the rules of a tier price.
func (in PassPriceInput) clean() (PassPriceInput, error) {
	var problems fieldErrors

	in.Name = problems.required("name", in.Name, maxPassPriceNameLength)
	in.Description = problems.optional("description", in.Description, maxPassPriceDescriptionLength)
	var invalid *ValidationError
	if errors.As(validAmount(in.Amount), &invalid) {
		problems = append(problems, invalid.Fields...)
	}
	if in.Visibility != VisibilityPublic && in.Visibility != VisibilityAdmin {
		problems.add("visibility", fmt.Sprintf("must be %s or %s", VisibilityPublic, VisibilityAdmin))
	}

	if len(problems) > 0 {
		return PassPriceInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}
