package event

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// TicketStatus is whether a ticket is for sale. Selling it (a booking) is recorded elsewhere, in
// M3; these are the admin's states.
type TicketStatus string

const (
	TicketAvailable TicketStatus = "available" // can be booked
	TicketHeld      TicketStatus = "held"      // kept out of public sale by an admin hold
	TicketKilled    TicketStatus = "killed"    // removed from sale for good, e.g. a blocked seat
)

// Ticket is one sellable unit of an event, with its tier, section and, for a seated ticket, seat.
// A standing ticket has no seat: SeatID, RowLabel and SeatLabel are nil.
type Ticket struct {
	ID          uuid.UUID
	Kind        TierKind
	Status      TicketStatus
	TierID      uuid.UUID
	TierName    string
	SectionID   uuid.UUID
	SectionName string
	SeatID      *uuid.UUID
	RowLabel    *string
	SeatLabel   *string
}

// The page sizes of ListTickets. Larger than other lists: a ticket is a small row and an event can
// have tens of thousands.
const (
	DefaultTicketPageSize = 100
	MaxTicketPageSize     = 500
)

// TicketFilter narrows ListTickets to one tier, one section, or both. A nil field doesn't filter.
// An id that isn't the event's tier or section just finds no tickets.
type TicketFilter struct {
	TierID    *uuid.UUID
	SectionID *uuid.UUID
}

// TicketCursor is a position in the ticket list, which is in the layout's order: by section
// (position, then name), row position and seat position (0 for a standing place), then id. A page
// starts right after it.
type TicketCursor struct {
	SectionPosition int
	SectionName     string
	RowPosition     int
	SeatPosition    int
	ID              uuid.UUID
}

// TicketPage is one page of tickets. Next is where the next page starts, nil on the last page.
type TicketPage struct {
	Tickets []Ticket
	Next    *TicketCursor
}

// ListTickets returns up to limit tickets of the event in the layout's order, starting after the
// cursor (nil starts at the beginning), keeping only those the filter names. It is keyset
// pagination, as VenueService.List explains. An unknown event is ErrEventNotFound, and a limit
// outside 1..MaxTicketPageSize a *ValidationError.
//
// Like ListPlaces, it reads without a lock or a transaction: a page shows what was true when it
// was read, and tickets created or deleted between two pages don't shift the pages.
func (s *TicketService) ListTickets(ctx context.Context, eventID uuid.UUID, filter TicketFilter, after *TicketCursor, limit int) (TicketPage, error) {
	if limit < 1 || limit > MaxTicketPageSize {
		return TicketPage{}, &ValidationError{Fields: []FieldError{
			{Field: "limit", Message: fmt.Sprintf("must be between 1 and %d", MaxTicketPageSize)},
		}}
	}
	// No rows come back both for an event without tickets and for an unknown one, so the event is
	// read first to tell them apart, as in EventService.ListBySeries.
	if _, err := s.queries.GetEvent(ctx, eventID); errors.Is(err, pgx.ErrNoRows) {
		return TicketPage{}, ErrEventNotFound
	} else if err != nil {
		return TicketPage{}, fmt.Errorf("get event %s: %w", eventID, err)
	}

	// One row more than asked for tells whether another page follows. Without a cursor, the zero
	// values come before every ticket, since section positions start at 1.
	params := eventdb.ListEventTicketsParams{EventID: eventID, TierID: filter.TierID,
		SectionID: filter.SectionID, PageSize: int32(limit + 1)}
	if after != nil {
		params.AfterSectionPosition = int32(after.SectionPosition)
		params.AfterSectionName = after.SectionName
		params.AfterRowPosition = int32(after.RowPosition)
		params.AfterSeatPosition = int32(after.SeatPosition)
		params.AfterID = after.ID
	}
	rows, err := s.queries.ListEventTickets(ctx, params)
	if err != nil {
		return TicketPage{}, fmt.Errorf("list tickets of event %s: %w", eventID, err)
	}

	var page TicketPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &TicketCursor{SectionPosition: int(last.SectionPosition), SectionName: last.SectionName,
			RowPosition: int(last.RowPosition), SeatPosition: int(last.SeatPosition), ID: last.ID}
	}
	page.Tickets = make([]Ticket, len(rows))
	for i, r := range rows {
		page.Tickets[i] = Ticket{ID: r.ID, Kind: TierKind(r.Kind), Status: TicketStatus(r.Status),
			TierID: r.TierID, TierName: r.TierName, SectionID: r.SectionID, SectionName: r.SectionName,
			SeatID: r.SeatID, RowLabel: r.RowLabel, SeatLabel: r.SeatLabel}
	}
	return page, nil
}
