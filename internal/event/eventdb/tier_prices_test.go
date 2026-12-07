package eventdb_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// createTierPrice stores the price of the ticket type in the tier and returns it.
func createTierPrice(t *testing.T, q *eventdb.Queries, tier eventdb.TicketTier, ticketType eventdb.TicketType,
	amount int64) eventdb.TierPrice {
	t.Helper()
	price, err := q.CreateTierPrice(t.Context(), eventdb.CreateTierPriceParams{
		TierID: tier.ID, TicketTypeID: ticketType.ID, EventID: tier.EventID, PriceAmount: amount})
	if err != nil {
		t.Fatalf("CreateTierPrice %s in %s: %v", ticketType.Name, tier.Name, err)
	}
	return price
}

func TestCreateTierPrice_StoresEveryColumn(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	tier, adult := createTier(t, q, tierIn(e.ID, "Floor")), createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))

	created := createTierPrice(t, q, tier, adult, 45000)
	got, err := q.GetTierPrice(t.Context(), eventdb.GetTierPriceParams{TierID: tier.ID, TicketTypeID: adult.ID})
	if err != nil {
		t.Fatalf("GetTierPrice: %v", err)
	}
	if got.TierID != tier.ID || got.TicketTypeID != adult.ID || got.EventID != e.ID || got.PriceAmount != 45000 ||
		got.Version != 1 || got.CreatedAt.IsZero() || !got.UpdatedAt.Equal(got.CreatedAt) || got != created {
		t.Errorf("got %+v, want 45000 for Adult in Floor, version 1", got)
	}
}

// The service recognizes these by the constraint's name.
func TestCreateTierPrice_Violations(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e, other := newDraftEvent(t, pool), newDraftEvent(t, pool)
	tier, adult := createTier(t, q, tierIn(e.ID, "Floor")), createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))
	otherTier, otherType := createTier(t, q, tierIn(other.ID, "Floor")), createTicketType(t, q, ticketTypeIn(other.ID, "Adult"))
	createTierPrice(t, q, tier, adult, 45000)

	create := func(tierID, typeID, eventID uuid.UUID, amount int64) error {
		_, err := q.CreateTierPrice(t.Context(), eventdb.CreateTierPriceParams{
			TierID: tierID, TicketTypeID: typeID, EventID: eventID, PriceAmount: amount})
		return err
	}
	for _, tt := range []struct {
		name string
		err  error
		want func(error) bool
		what string
	}{
		{"the pair has a price", create(tier.ID, adult.ID, e.ID, 100),
			func(err error) bool { return postgres.IsUniqueViolation(err, "tier_prices_pkey") }, "tier_prices_pkey"},
		{"a ticket type of another event", create(tier.ID, otherType.ID, e.ID, 100),
			func(err error) bool { return postgres.IsForeignKeyViolation(err, "tier_prices_ticket_type_id_fkey") },
			"tier_prices_ticket_type_id_fkey"},
		{"an unknown ticket type", create(tier.ID, uuid.New(), e.ID, 100),
			func(err error) bool { return postgres.IsForeignKeyViolation(err, "tier_prices_ticket_type_id_fkey") },
			"tier_prices_ticket_type_id_fkey"},
		{"a tier of another event", create(otherTier.ID, adult.ID, e.ID, 100),
			func(err error) bool { return postgres.IsForeignKeyViolation(err, "tier_prices_tier_id_fkey") },
			"tier_prices_tier_id_fkey"},
		{"a negative amount", create(tier.ID, adult.ID, e.ID, -1),
			func(err error) bool { return err != nil }, "a CHECK violation"},
	} {
		if !tt.want(tt.err) {
			t.Errorf("%s: got %v, want %s", tt.name, tt.err, tt.what)
		}
	}
	createTierPrice(t, q, otherTier, otherType, 100) // the other event's own pair
}

func TestGetTierPrice_UnknownPairIsErrNoRows(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	tier, adult := createTier(t, q, tierIn(e.ID, "Floor")), createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))

	if _, err := q.GetTierPrice(t.Context(), eventdb.GetTierPriceParams{TierID: tier.ID, TicketTypeID: adult.ID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetTierPrice: got %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.GetTierPriceForUpdate(t.Context(), eventdb.GetTierPriceForUpdateParams{TierID: tier.ID, TicketTypeID: adult.ID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetTierPriceForUpdate: got %v, want pgx.ErrNoRows", err)
	}
}

// The matrix is listed row by row: tiers and then types, each in creation order, not by name.
func TestListEventTierPrices_ByTierThenTicketType(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e, other := newDraftEvent(t, pool), newDraftEvent(t, pool)
	stalls, balcony := createTier(t, q, tierIn(e.ID, "Stalls")), createTier(t, q, tierIn(e.ID, "Balcony"))
	student, adult := createTicketType(t, q, ticketTypeIn(e.ID, "Student")), createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))
	createTierPrice(t, q, balcony, adult, 3)
	createTierPrice(t, q, stalls, adult, 2)
	createTierPrice(t, q, balcony, student, 4)
	createTierPrice(t, q, stalls, student, 1)
	createTierPrice(t, q, createTier(t, q, tierIn(other.ID, "Floor")), createTicketType(t, q, ticketTypeIn(other.ID, "Adult")), 9)

	prices, err := q.ListEventTierPrices(t.Context(), e.ID)
	if err != nil {
		t.Fatalf("ListEventTierPrices: %v", err)
	}
	var amounts []int64
	for _, p := range prices {
		amounts = append(amounts, p.PriceAmount)
	}
	if len(amounts) != 4 || amounts[0] != 1 || amounts[1] != 2 || amounts[2] != 4 || amounts[3] != 3 {
		t.Errorf("got amounts %v, want [1 2 4 3]: Stalls (Student, Adult), then Balcony (Student, Adult)", amounts)
	}
	if none, err := q.ListEventTierPrices(t.Context(), uuid.New()); err != nil || len(none) != 0 {
		t.Errorf("unknown event: got %v, %v; want none", none, err)
	}
}

func TestUpdateTierPrice_SetsTheAmountAndChecksTheVersion(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	tier, adult := createTier(t, q, tierIn(e.ID, "Floor")), createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))
	created := createTierPrice(t, q, tier, adult, 45000)

	params := eventdb.UpdateTierPriceParams{TierID: tier.ID, TicketTypeID: adult.ID, Version: 1, PriceAmount: 0}
	updated, err := q.UpdateTierPrice(t.Context(), params)
	if err != nil {
		t.Fatalf("UpdateTierPrice: %v", err)
	}
	if updated.PriceAmount != 0 || updated.Version != 2 || !updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("got %+v, want 0 (free), version 2", updated)
	}
	if _, err := q.UpdateTierPrice(t.Context(), params); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("a stale version: got %v, want pgx.ErrNoRows", err)
	}
}

func TestDeleteTierPrice(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	tier, adult := createTier(t, q, tierIn(e.ID, "Floor")), createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))
	createTierPrice(t, q, tier, adult, 45000)

	del := func(version int32) (int64, error) {
		return q.DeleteTierPrice(t.Context(), eventdb.DeleteTierPriceParams{TierID: tier.ID, TicketTypeID: adult.ID, Version: version})
	}
	if n, err := del(2); n != 0 || err != nil {
		t.Errorf("a wrong version: got %d, %v; want 0 rows", n, err)
	}
	if n, err := del(1); n != 1 || err != nil {
		t.Errorf("delete: got %d, %v; want 1 row", n, err)
	}
	if n, err := del(1); n != 0 || err != nil {
		t.Errorf("already deleted: got %d, %v; want 0 rows", n, err)
	}
}

func TestEventHasTierPrices(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	priced, unpriced := newDraftEvent(t, pool), newDraftEvent(t, pool)
	createTierPrice(t, q, createTier(t, q, tierIn(priced.ID, "Floor")), createTicketType(t, q, ticketTypeIn(priced.ID, "Adult")), 0)
	createTier(t, q, tierIn(unpriced.ID, "Floor")) // a tier and a type, but no price
	createTicketType(t, q, ticketTypeIn(unpriced.ID, "Adult"))

	for _, tt := range []struct {
		name string
		id   uuid.UUID
		want bool
	}{{"priced", priced.ID, true}, {"unpriced", unpriced.ID, false}} {
		if got, err := q.EventHasTierPrices(t.Context(), tt.id); err != nil || got != tt.want {
			t.Errorf("%s: got %v, %v; want %v", tt.name, got, err, tt.want)
		}
	}
}
