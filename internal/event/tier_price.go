package event

import (
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The price's errors. httpapi turns ErrTierPriceNotFound into 404 Not Found and the others into
// 409 Conflict. Changes after announcing are ErrTicketSetupLocked, as for tiers.
var (
	// ErrTierPriceNotFound: the ticket type has no price in the tier, or one of the two doesn't
	// exist.
	ErrTierPriceNotFound = errors.New("price not found")
	// ErrTierPriceExists: the ticket type already has a price in the tier; change that one.
	ErrTierPriceExists = errors.New("price exists")
	// ErrEventHasPrices: the event's currency can't change, since its prices are amounts in it.
	ErrEventHasPrices = errors.New("event has prices")
)

// MaxPriceAmount is the largest price in minor units: 999,999.99 in a currency with two decimals.
// It is Stripe's limit for one amount (eight digits), which the payments (M3) will send.
const MaxPriceAmount = 99_999_999

// TierPrice is what one ticket type costs in one tier of an event: one cell of the price matrix.
// It has no id of its own; the tier and the ticket type name it. A type without a price in a tier
// isn't sold there.
type TierPrice struct {
	TierID       uuid.UUID
	TicketTypeID uuid.UUID
	EventID      uuid.UUID // the event of both
	// In minor units of the event's currency: 45000 is 450.00 TRY. 0 is a free ticket.
	Amount    int64
	Version   int // as Venue.Version
	CreatedAt time.Time
	UpdatedAt time.Time
}

// toTierPrice converts a row of the tier_prices table into a TierPrice.
func toTierPrice(row eventdb.TierPrice) TierPrice {
	return TierPrice{
		TierID: row.TierID, TicketTypeID: row.TicketTypeID, EventID: row.EventID, Amount: row.PriceAmount,
		Version: int(row.Version), CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// TierPriceInput is what an admin sends to create a price in a tier. Only the amount changes
// afterwards: a price for another ticket type is another price.
type TierPriceInput struct {
	TicketTypeID uuid.UUID
	// Required. A pointer, so that a missing amount is an error rather than 0, a free ticket.
	Amount *int64
}

// validAmount returns a *ValidationError unless amount is a valid price. nil is missing.
func validAmount(amount *int64) error {
	switch {
	case amount == nil:
		return &ValidationError{Fields: []FieldError{{Field: "amount", Message: "is required"}}}
	case *amount < 0 || *amount > MaxPriceAmount:
		return &ValidationError{Fields: []FieldError{
			{Field: "amount", Message: fmt.Sprintf("must be between 0 and %d", MaxPriceAmount)}}}
	}
	return nil
}

// unknownTicketType is the error for a ticket_type_id that names no ticket type of the tier's
// event: a field error, like an unknown layout_id, since the URL names a tier that exists.
func unknownTicketType() error {
	return &ValidationError{Fields: []FieldError{{Field: "ticket_type_id", Message: "no ticket type of this event has this id"}}}
}
