package event

import (
	"errors"
	"fmt"
	"math"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The tier's errors. httpapi turns ErrTierNotFound into 404 Not Found and the others into 409
// Conflict.
var (
	// ErrTierNotFound: no tier has the requested id.
	ErrTierNotFound = errors.New("tier not found")
	// ErrTierNameTaken: another tier of the event already has this name, ignoring case.
	ErrTierNameTaken = errors.New("tier name is taken")
	// ErrTierHasTickets: how a tier is sold (SoldAs) can't change while it has tickets.
	ErrTierHasTickets = errors.New("tier has tickets")
	// ErrTierHasPrices: a tier with prices can't be sold only through passes (SoldViaPassOnly), since
	// the pass's price applies and its own would never be charged; delete them first.
	ErrTierHasPrices = errors.New("tier has prices")
	// ErrTierUsedByPass: a tier a pass takes tickets from can't go back to SoldViaSingle.
	ErrTierUsedByPass = errors.New("tier is used by a pass")
	// ErrTierPassOnly: a tier sold only through passes has no prices of its own.
	ErrTierPassOnly = errors.New("tier is sold only through passes")
	// ErrTicketSetupLocked: the event is announced, or was before it was cancelled, so what it
	// sells (its tiers, ticket types and prices) no longer changes. The rules for changing an announced
	// event come in M1 step 11.
	ErrTicketSetupLocked = errors.New("event has been announced")
)

// TierKind is what a tier sells: chosen seats, or places in standing sections. It is chosen when
// the tier is created and never changes, like SectionKind.
type TierKind string

const (
	TierSeated   TierKind = "seated"
	TierStanding TierKind = "standing"
)

// SoldAs is how a tier's places are sold.
type SoldAs string

const (
	SoldAsSeat    SoldAs = "seat"    // one at a time, the usual case
	SoldAsSection SoldAs = "section" // only whole sections: a box, a table
)

// SoldVia is who sells a tier's tickets: single tickets, passes (M1 step 9b), or both.
type SoldVia string

const (
	SoldViaSingle   SoldVia = "single"    // sold on their own, at the tier's prices: the usual case
	SoldViaPassOnly SoldVia = "pass_only" // only through passes: a pass's quota, with no prices of its own
	SoldViaShared   SoldVia = "shared"    // both: a pool single tickets and passes compete for
)

// Tier is a price level of an event: where a ticket is, e.g. "VIP". It has no section: what it
// sells is its tickets, each of which is in a section, so one tier can cover several sections
// and one section can be split between tiers. What it costs is in its prices.
type Tier struct {
	ID          uuid.UUID
	EventID     uuid.UUID // a tier never moves to another event
	Name        string
	Description *string
	Kind        TierKind
	// At most this many of the tier's tickets per customer (sections when SoldAs is section); nil
	// for no limit.
	PerCustomerLimit *int
	SoldAs           SoldAs
	SoldVia          SoldVia
	Version          int // as Venue.Version
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// toTier converts a row of the ticket_tiers table into a Tier.
func toTier(row eventdb.TicketTier) Tier {
	t := Tier{
		ID: row.ID, EventID: row.EventID, Name: row.Name, Description: row.Description,
		Kind: TierKind(row.Kind), SoldAs: SoldAs(row.SoldAs), SoldVia: SoldVia(row.SoldVia), // the CHECKs allow only our values
		Version: int(row.Version), CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
	if row.PerCustomerLimit != nil {
		t.PerCustomerLimit = new(int(*row.PerCustomerLimit)) // int32 → int always fits
	}
	return t
}

// The limits of migration 8's CHECKs.
const (
	maxTierNameLength        = 100
	maxTierDescriptionLength = 2000
)

// TierInput is every field of a tier an admin sets, like SectionInput for sections. Kind is set
// on create and can't change afterwards (Update refuses a different one).
type TierInput struct {
	Name             string
	Description      *string
	Kind             TierKind
	PerCustomerLimit *int
	SoldAs           SoldAs
	SoldVia          SoldVia
}

// input returns the tier's values, the starting point of an update, like Section.input.
func (t Tier) input() TierInput {
	return TierInput{
		Name: t.Name, Description: t.Description, Kind: t.Kind,
		PerCustomerLimit: t.PerCustomerLimit, SoldAs: t.SoldAs, SoldVia: t.SoldVia,
	}
}

// clean returns the input as it will be stored, or a *ValidationError listing every broken rule.
// stored is the kind of the tier being changed, which it must keep, or nil for a new tier.
func (in TierInput) clean(stored *TierKind) (TierInput, error) {
	var problems fieldErrors

	in.Name = problems.required("name", in.Name, maxTierNameLength)
	in.Description = problems.optional("description", in.Description, maxTierDescriptionLength)
	switch {
	case stored != nil && in.Kind != *stored:
		problems.add("kind", "can't be changed: delete the tier and create another")
	case in.Kind != TierSeated && in.Kind != TierStanding:
		problems.add("kind", fmt.Sprintf("must be %s or %s", TierSeated, TierStanding))
	}
	if l := in.PerCustomerLimit; l != nil && (*l < 1 || *l > math.MaxInt32) {
		problems.add("per_customer_limit", fmt.Sprintf("must be between 1 and %d", math.MaxInt32))
	}
	if in.SoldAs != SoldAsSeat && in.SoldAs != SoldAsSection {
		problems.add("sold_as", fmt.Sprintf("must be %s or %s", SoldAsSeat, SoldAsSection))
	}
	switch {
	case in.SoldVia != SoldViaSingle && in.SoldVia != SoldViaPassOnly && in.SoldVia != SoldViaShared:
		problems.add("sold_via", fmt.Sprintf("must be %s, %s or %s", SoldViaSingle, SoldViaPassOnly, SoldViaShared))
	case in.SoldAs == SoldAsSection && in.SoldVia != SoldViaSingle:
		// ticket_tiers_section_sold_alone: a pass takes one ticket per event, which would break a
		// table up.
		problems.add("sold_via", fmt.Sprintf("must be %s for a tier sold as whole sections: a pass would split them", SoldViaSingle))
	}

	if len(problems) > 0 {
		return TierInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}

// limit returns PerCustomerLimit as its column's type; clean checked it fits.
func (in TierInput) limit() *int32 {
	if in.PerCustomerLimit == nil {
		return nil
	}
	return new(int32(*in.PerCustomerLimit))
}
