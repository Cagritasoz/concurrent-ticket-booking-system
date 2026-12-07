package event

import (
	"errors"
	"fmt"
	"math"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The pass's errors. httpapi turns ErrPassNotFound into 404 Not Found and the others into 409
// Conflict.
var (
	// ErrPassNotFound: no pass has the requested id.
	ErrPassNotFound = errors.New("pass not found")
	// ErrPassNameTaken: another pass of the series already has this name, ignoring case.
	ErrPassNameTaken = errors.New("pass name is taken")
	// ErrPassNotDraft: only a draft pass changes; an announced one changes through its lifecycle
	// (M1 step 10).
	ErrPassNotDraft = errors.New("pass is not a draft")
	// ErrPassAnnounced: an announced (or cancelled) pass may have been sold, so it stays for
	// history: it can't be deleted, only cancelled.
	ErrPassAnnounced = errors.New("pass is announced")
)

// PassSeatSelection is how a seated pass's seats are chosen. A standing pass has none.
type PassSeatSelection string

const (
	// SameSeat: one seat, picked once, in every event of the pass (a season ticket). Its events
	// use one layout or copies of it.
	SameSeat PassSeatSelection = "same_seat"
	// PerEvent: a seat in each event, picked or assigned when booking (a theater subscription
	// across stages).
	PerEvent PassSeatSelection = "per_event"
)

// PassStatus is where a pass is in its lifecycle: an event's names without the venue's steps.
// Passes are drafts until the lifecycle is built (M1 step 10).
type PassStatus string

const (
	PassDraft     PassStatus = "draft"     // being set up: not visible, can be deleted
	PassAnnounced PassStatus = "announced" // visible, sold from on_sale_at (M3)
	PassCancelled PassStatus = "cancelled" // was announced and is no longer sold
)

// Pass is a product of a series that grants one ticket in each of several of its events: a
// festival's 3-day pass, a season ticket. It has no inventory of its own: each ticket comes from a
// tier of the event (the events it covers, M1 step 9b), so passes and single tickets never
// oversell each other. Its price options are its own (M1 step 9b).
type Pass struct {
	ID          uuid.UUID
	SeriesID    uuid.UUID // a pass never moves to another series
	Name        string
	Description *string
	// Kind is the kind of the tiers its tickets come from, chosen at creation like a tier's.
	Kind TierKind
	// SeatSelection is set for a seated pass and nil for a standing one; chosen at creation.
	SeatSelection    *PassSeatSelection
	Currency         string // of its prices and of every event it covers
	PerCustomerLimit *int   // passes per customer, nil for no limit (M3)
	OnSaleAt         *time.Time
	Status           PassStatus
	AnnouncedAt      *time.Time
	CancelledAt      *time.Time
	Version          int // as Venue.Version
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// toPass converts a row of the passes table into a Pass, its times in UTC like toEvent.
func toPass(row eventdb.Pass) Pass {
	p := Pass{
		ID: row.ID, SeriesID: row.SeriesID, Name: row.Name, Description: row.Description,
		Kind: TierKind(row.Kind), Currency: row.Currency, Status: PassStatus(row.Status), // the CHECKs allow only our values
		OnSaleAt: utcPtr(row.OnSaleAt), AnnouncedAt: utcPtr(row.AnnouncedAt), CancelledAt: utcPtr(row.CancelledAt),
		Version: int(row.Version), CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
	if row.SeatSelection != nil {
		p.SeatSelection = new(PassSeatSelection(*row.SeatSelection))
	}
	if row.PerCustomerLimit != nil {
		p.PerCustomerLimit = new(int(*row.PerCustomerLimit)) // int32 → int always fits
	}
	return p
}

// The limits of migration 13's CHECKs.
const (
	maxPassNameLength        = 100
	maxPassDescriptionLength = 2000
)

// PassInput is every field of a pass an admin sets. Kind and SeatSelection are set on create and
// can't change afterwards (Update refuses different ones); the series is the one the pass is
// created in.
type PassInput struct {
	Name             string
	Description      *string
	Kind             TierKind
	SeatSelection    *PassSeatSelection
	Currency         string
	PerCustomerLimit *int
	OnSaleAt         *time.Time
}

// input returns the pass's values, the starting point of an update.
func (p Pass) input() PassInput {
	return PassInput{
		Name: p.Name, Description: p.Description, Kind: p.Kind, SeatSelection: p.SeatSelection,
		Currency: p.Currency, PerCustomerLimit: p.PerCustomerLimit, OnSaleAt: p.OnSaleAt,
	}
}

// clean returns the input as it will be stored, or a *ValidationError listing every broken rule.
// stored is the pass being changed, whose kind and seat selection it must keep, or nil for a new
// pass. on_sale_at needs no cleaning: pgx sends it to the microsecond and toPass returns it in UTC.
func (in PassInput) clean(stored *Pass) (PassInput, error) {
	var problems fieldErrors

	in.Name = problems.required("name", in.Name, maxPassNameLength)
	in.Description = problems.optional("description", in.Description, maxPassDescriptionLength)

	if stored != nil {
		// Fixed at creation. PATCH can't send them (unknown fields), so this guards other callers.
		if in.Kind != stored.Kind {
			problems.add("kind", "can't be changed: delete the pass and create another")
		}
		if !equalSeatSelection(in.SeatSelection, stored.SeatSelection) {
			problems.add("seat_selection", "can't be changed: delete the pass and create another")
		}
	} else {
		switch in.Kind {
		case TierSeated:
			if in.SeatSelection == nil {
				problems.add("seat_selection", fmt.Sprintf("is required for a seated pass: %s or %s", SameSeat, PerEvent))
			} else if s := *in.SeatSelection; s != SameSeat && s != PerEvent {
				problems.add("seat_selection", fmt.Sprintf("must be %s or %s", SameSeat, PerEvent))
			}
		case TierStanding:
			if in.SeatSelection != nil {
				problems.add("seat_selection", "must be left out for a standing pass: it has no seats")
			}
		default:
			problems.add("kind", fmt.Sprintf("must be %s or %s", TierSeated, TierStanding))
		}
	}

	if !currencyCode.MatchString(in.Currency) {
		problems.add("currency", "must be a three-letter ISO 4217 code in capital letters, e.g. TRY")
	}
	if l := in.PerCustomerLimit; l != nil && (*l < 1 || *l > math.MaxInt32) {
		problems.add("per_customer_limit", fmt.Sprintf("must be between 1 and %d", math.MaxInt32))
	}

	if len(problems) > 0 {
		return PassInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}

// equalSeatSelection reports whether two optional seat selections are the same.
func equalSeatSelection(a, b *PassSeatSelection) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// limit returns PerCustomerLimit as its column's type; clean checked it fits.
func (in PassInput) limit() *int32 {
	if in.PerCustomerLimit == nil {
		return nil
	}
	return new(int32(*in.PerCustomerLimit))
}

// seatSelection returns SeatSelection as its column's type.
func (in PassInput) seatSelection() *string {
	if in.SeatSelection == nil {
		return nil
	}
	return new(string(*in.SeatSelection))
}
