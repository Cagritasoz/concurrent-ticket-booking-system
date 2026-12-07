package eventdb_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// newDraftEvent stores a draft event, with everything it is in, and returns it.
func newDraftEvent(t *testing.T, pool *pgxpool.Pool) eventdb.Event {
	t.Helper()
	return createEvent(t, eventdb.New(pool), eventIn(newDraftLayout(t, pool), "Duman", 14))
}

// tierIn returns the parameters of a minimal standing tier of the event.
func tierIn(eventID uuid.UUID, name string) eventdb.CreateTierParams {
	return eventdb.CreateTierParams{EventID: eventID, Name: name, Kind: "standing", SoldAs: "seat", SoldVia: "single"}
}

// createTier stores a tier and returns it.
func createTier(t *testing.T, q *eventdb.Queries, params eventdb.CreateTierParams) eventdb.TicketTier {
	t.Helper()
	tier, err := q.CreateTier(t.Context(), params)
	if err != nil {
		t.Fatalf("CreateTier %q: %v", params.Name, err)
	}
	return tier
}

// insertStandingTicket puts one ticket in a standing tier with plain SQL, in a new standing section
// of the event's layout. The ticket queries come later in M1 step 9.
func insertStandingTicket(t *testing.T, pool *pgxpool.Pool, e eventdb.Event, tierID uuid.UUID) {
	t.Helper()
	section := createSection(t, eventdb.New(pool), standing(e.LayoutID, "Floor", 1))
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO tickets (event_id, tier_id, kind, section_id) VALUES ($1, $2, 'standing', $3)`,
		e.ID, tierID, section.ID); err != nil {
		t.Fatalf("insert ticket: %v", err)
	}
}

func TestCreateTier_StoresEveryColumn(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)

	for name, params := range map[string]eventdb.CreateTierParams{
		"all columns": {EventID: e.ID, Name: "Boxes", Description: new("Includes a drink."), Kind: "seated",
			PerCustomerLimit: new(int32(2)), SoldAs: "section", SoldVia: "single"},
		"only required columns": tierIn(e.ID, "Floor"),
	} {
		t.Run(name, func(t *testing.T) {
			created := createTier(t, q, params)
			got, err := q.GetTier(t.Context(), created.ID)
			if err != nil {
				t.Fatalf("GetTier: %v", err)
			}
			if got.ID == uuid.Nil() || got.Version != 1 || got.SoldVia != "single" ||
				got.EventID != params.EventID || got.Name != params.Name || got.Kind != params.Kind ||
				!equalPtr(got.Description, params.Description) ||
				!equalPtr(got.PerCustomerLimit, params.PerCustomerLimit) || got.SoldAs != params.SoldAs ||
				got.CreatedAt.IsZero() || !got.UpdatedAt.Equal(got.CreatedAt) {
				t.Errorf("got %+v, want the columns of %+v, sold via single, version 1", got, params)
			}
		})
	}
}

// The service recognizes these by the constraint's name.
func TestCreateTier_Violations(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e, other := newDraftEvent(t, pool), newDraftEvent(t, pool)
	createTier(t, q, tierIn(e.ID, "Floor"))

	if _, err := q.CreateTier(t.Context(), tierIn(e.ID, "FLOOR")); !postgres.IsUniqueViolation(err, "ticket_tiers_event_id_name_key") {
		t.Errorf("a taken name: got %v, want a violation of ticket_tiers_event_id_name_key", err)
	}
	if _, err := q.CreateTier(t.Context(), tierIn(uuid.New(), "Floor")); !postgres.IsForeignKeyViolation(err, "ticket_tiers_event_id_fkey") {
		t.Errorf("an unknown event: got %v, want a violation of ticket_tiers_event_id_fkey", err)
	}
	createTier(t, q, tierIn(other.ID, "Floor")) // another event can use the name
}

func TestGetTier_UnknownIDIsErrNoRows(t *testing.T) {
	q := eventdb.New(newPool(t))

	if _, err := q.GetTier(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetTier: got %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.GetTierForUpdate(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetTierForUpdate: got %v, want pgx.ErrNoRows", err)
	}
}

func TestListTiers_OfOneEventInCreationOrder(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e, other := newDraftEvent(t, pool), newDraftEvent(t, pool)
	for _, name := range []string{"VIP", "Standard", "Balcony"} {
		createTier(t, q, tierIn(e.ID, name))
	}
	createTier(t, q, tierIn(other.ID, "Another event's"))

	tiers, err := q.ListTiers(t.Context(), e.ID)
	if err != nil {
		t.Fatalf("ListTiers: %v", err)
	}
	var names []string
	for _, tier := range tiers {
		names = append(names, tier.Name)
	}
	if want := []string{"VIP", "Standard", "Balcony"}; !equalNames(names, want) {
		t.Errorf("got %q, want %q", names, want)
	}
	if none, err := q.ListTiers(t.Context(), uuid.New()); err != nil || len(none) != 0 {
		t.Errorf("unknown event: got %v, %v; want none", none, err)
	}
}

func TestUpdateTier_ReplacesColumnsAndChecksTheVersion(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	created := createTier(t, q, tierIn(e.ID, "Floor"))
	createTier(t, q, tierIn(e.ID, "VIP"))

	params := eventdb.UpdateTierParams{ID: created.ID, Version: 1, Name: "Early bird",
		Description: new("First 100."), PerCustomerLimit: new(int32(4)), SoldAs: "section", SoldVia: "single"}
	updated, err := q.UpdateTier(t.Context(), params)
	if err != nil {
		t.Fatalf("UpdateTier: %v", err)
	}
	if updated.Name != params.Name || !equalPtr(updated.Description, params.Description) ||
		!equalPtr(updated.PerCustomerLimit, params.PerCustomerLimit) || updated.SoldAs != "section" ||
		updated.Kind != "standing" || updated.EventID != e.ID || updated.Version != 2 ||
		!updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("got %+v, want the new values, the same kind and event, version 2", updated)
	}

	if _, err := q.UpdateTier(t.Context(), params); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("a stale version: got %v, want pgx.ErrNoRows", err)
	}
	unknown := params
	unknown.ID = uuid.New()
	if _, err := q.UpdateTier(t.Context(), unknown); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("an unknown id: got %v, want pgx.ErrNoRows", err)
	}
	params.Version, params.Name = 2, "vip"
	if _, err := q.UpdateTier(t.Context(), params); !postgres.IsUniqueViolation(err, "ticket_tiers_event_id_name_key") {
		t.Errorf("a taken name: got %v, want a violation of ticket_tiers_event_id_name_key", err)
	}
}

// Prices go with their tier; tickets keep it.
func TestDeleteTier(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	priced, withTicket := createTier(t, q, tierIn(e.ID, "VIP")), createTier(t, q, tierIn(e.ID, "Floor"))
	if _, err := pool.Exec(t.Context(), `WITH adult AS (
			INSERT INTO ticket_types (event_id, name) VALUES ($1, 'Adult') RETURNING id)
		INSERT INTO tier_prices (tier_id, ticket_type_id, event_id, price_amount)
		SELECT $2, id, $1, 45000 FROM adult`, e.ID, priced.ID); err != nil {
		t.Fatalf("insert price: %v", err)
	}
	insertStandingTicket(t, pool, e, withTicket.ID)

	del := func(id uuid.UUID, version int32) (int64, error) {
		return q.DeleteTier(t.Context(), eventdb.DeleteTierParams{ID: id, Version: version})
	}
	if n, err := del(priced.ID, 2); n != 0 || err != nil {
		t.Errorf("a wrong version: got %d, %v; want 0 rows", n, err)
	}
	if n, err := del(priced.ID, 1); n != 1 || err != nil {
		t.Errorf("with a price: got %d, %v; want 1 row", n, err)
	}
	if n, err := del(priced.ID, 1); n != 0 || err != nil {
		t.Errorf("already deleted: got %d, %v; want 0 rows", n, err)
	}
	if _, err := del(withTicket.ID, 1); !postgres.IsForeignKeyViolation(err, "tickets_tier_id_fkey") {
		t.Errorf("with a ticket: got %v, want a violation of tickets_tier_id_fkey", err)
	}
}

func TestTierHasTickets(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	empty, full := createTier(t, q, tierIn(e.ID, "VIP")), createTier(t, q, tierIn(e.ID, "Floor"))
	insertStandingTicket(t, pool, e, full.ID)

	for _, tt := range []struct {
		tier eventdb.TicketTier
		want bool
	}{{empty, false}, {full, true}} {
		if got, err := q.TierHasTickets(t.Context(), tt.tier.ID); err != nil || got != tt.want {
			t.Errorf("%s: got %v, %v; want %v", tt.tier.Name, got, err, tt.want)
		}
	}
}
