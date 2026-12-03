package event

import (
	"fmt"
	"math"
	"regexp"
	"time"
	"uuid"
)

// currencyCode is the shape of an ISO 4217 code, as migration 7's CHECK has it: three capital
// letters. Whether the code is assigned isn't checked, as for a venue's country code.
var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// EventInput is every field of a draft event an admin sets, like LayoutInput for layouts. The
// hall isn't in it (it is the layout's), nor the status (the lifecycle).
type EventInput struct {
	LayoutID          uuid.UUID
	SeriesID          *uuid.UUID // nil: in no series
	Name              string
	Description       *string
	StartsAt          time.Time
	EndsAt            time.Time
	DoorsOpenAt       *time.Time
	HallReservedFrom  *time.Time
	HallReservedUntil *time.Time
	OnSaleAt          *time.Time
	OffSaleAt         *time.Time
	Currency          string
	PerCustomerLimit  *int
}

// input returns the event's changeable values, the starting point of an update, like
// Layout.input.
func (e Event) input() EventInput {
	return EventInput{
		LayoutID: e.LayoutID, SeriesID: e.SeriesID, Name: e.Name, Description: e.Description,
		StartsAt: e.StartsAt, EndsAt: e.EndsAt, DoorsOpenAt: e.DoorsOpenAt,
		HallReservedFrom: e.HallReservedFrom, HallReservedUntil: e.HallReservedUntil,
		OnSaleAt: e.OnSaleAt, OffSaleAt: e.OffSaleAt,
		Currency: e.Currency, PerCustomerLimit: e.PerCustomerLimit,
	}
}

// clean returns the input as it will be stored, or a *ValidationError listing every broken rule.
// Text is handled as in VenueInput.clean. The times are checked against each other as migration
// 7's CHECKs do, field by field, so the caller learns every problem at once instead of the first
// CHECK the database meets. The start must also be after now when mustStartLater is set (a new
// event, or a changed start): a draft for a date that has passed can't happen.
//
// Every time is stored in UTC and to the microsecond, the precision of Postgres's timestamptz,
// so what the caller gets back is exactly what is stored.
func (in EventInput) clean(now time.Time, mustStartLater bool) (EventInput, error) {
	var problems fieldErrors

	if in.LayoutID == uuid.Nil() {
		problems.add("layout_id", "is required")
	}
	in.Name = problems.required("name", in.Name, maxNameLength)
	in.Description = problems.optional("description", in.Description, maxDescriptionLength)

	in.StartsAt, in.EndsAt = dbTime(in.StartsAt), dbTime(in.EndsAt)
	for _, t := range []**time.Time{&in.DoorsOpenAt, &in.HallReservedFrom, &in.HallReservedUntil, &in.OnSaleAt, &in.OffSaleAt} {
		if *t != nil {
			*t = new(dbTime(**t))
		}
	}

	starts, ends := !in.StartsAt.IsZero(), !in.EndsAt.IsZero()
	switch {
	case !starts:
		problems.add("starts_at", "is required")
	case mustStartLater && !in.StartsAt.After(now):
		problems.add("starts_at", "must be in the future")
	}
	switch {
	case !ends:
		problems.add("ends_at", "is required")
	case starts && !in.EndsAt.After(in.StartsAt):
		problems.add("ends_at", "must be after starts_at")
	}
	if d := in.DoorsOpenAt; d != nil && starts && d.After(in.StartsAt) {
		problems.add("doors_open_at", "must not be after starts_at")
	}
	// The hall is reserved from before the doors open, or the show starts when there is no door
	// time, until after it ends.
	if f := in.HallReservedFrom; f != nil && starts {
		if in.DoorsOpenAt != nil && f.After(*in.DoorsOpenAt) {
			problems.add("hall_reserved_from", "must not be after doors_open_at")
		} else if f.After(in.StartsAt) {
			problems.add("hall_reserved_from", "must not be after starts_at")
		}
	}
	if u := in.HallReservedUntil; u != nil && ends && u.Before(in.EndsAt) {
		problems.add("hall_reserved_until", "must not be before ends_at")
	}
	// Sales open before the show and close after they open, at the end at the latest.
	if on := in.OnSaleAt; on != nil && starts && !on.Before(in.StartsAt) {
		problems.add("on_sale_at", "must be before starts_at")
	}
	if off := in.OffSaleAt; off != nil {
		switch {
		case in.OnSaleAt != nil && !off.After(*in.OnSaleAt):
			problems.add("off_sale_at", "must be after on_sale_at")
		case ends && off.After(in.EndsAt):
			problems.add("off_sale_at", "must not be after ends_at")
		}
	}

	if !currencyCode.MatchString(in.Currency) {
		problems.add("currency", "must be a three-letter ISO 4217 code in capital letters, e.g. TRY")
	}
	if l := in.PerCustomerLimit; l != nil && (*l < 1 || *l > math.MaxInt32) {
		problems.add("per_customer_limit", fmt.Sprintf("must be between 1 and %d", math.MaxInt32))
	}

	if len(problems) > 0 {
		return EventInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}

// dbTime returns t as Postgres stores a timestamptz: in UTC, to the microsecond. The zero time
// stays zero, so "is required" can still see it.
func dbTime(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Microsecond)
}
