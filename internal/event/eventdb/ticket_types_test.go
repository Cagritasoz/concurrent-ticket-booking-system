package eventdb_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// ticketTypeIn returns the parameters of a minimal public ticket type of the event.
func ticketTypeIn(eventID uuid.UUID, name string) eventdb.CreateTicketTypeParams {
	return eventdb.CreateTicketTypeParams{EventID: eventID, Name: name, Visibility: "public"}
}

// createTicketType stores a ticket type and returns it.
func createTicketType(t *testing.T, q *eventdb.Queries, params eventdb.CreateTicketTypeParams) eventdb.TicketType {
	t.Helper()
	ticketType, err := q.CreateTicketType(t.Context(), params)
	if err != nil {
		t.Fatalf("CreateTicketType %q: %v", params.Name, err)
	}
	return ticketType
}

func TestCreateTicketType_StoresEveryColumn(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)

	for name, params := range map[string]eventdb.CreateTicketTypeParams{
		"all columns": {EventID: e.ID, Name: "Comp", Description: new("For a hold's guests."),
			Visibility: "admin"},
		"only required columns": ticketTypeIn(e.ID, "Adult"),
	} {
		t.Run(name, func(t *testing.T) {
			created := createTicketType(t, q, params)
			got, err := q.GetTicketType(t.Context(), created.ID)
			if err != nil {
				t.Fatalf("GetTicketType: %v", err)
			}
			if got.ID == uuid.Nil() || got.Version != 1 || got.EventID != params.EventID ||
				got.Name != params.Name || !equalPtr(got.Description, params.Description) ||
				got.Visibility != params.Visibility ||
				got.CreatedAt.IsZero() || !got.UpdatedAt.Equal(got.CreatedAt) {
				t.Errorf("got %+v, want the columns of %+v, version 1", got, params)
			}
		})
	}
}

// The service recognizes these by the constraint's name.
func TestCreateTicketType_Violations(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e, other := newDraftEvent(t, pool), newDraftEvent(t, pool)
	createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))

	if _, err := q.CreateTicketType(t.Context(), ticketTypeIn(e.ID, "ADULT")); !postgres.IsUniqueViolation(err, "ticket_types_event_id_name_key") {
		t.Errorf("a taken name: got %v, want a violation of ticket_types_event_id_name_key", err)
	}
	if _, err := q.CreateTicketType(t.Context(), ticketTypeIn(uuid.New(), "Adult")); !postgres.IsForeignKeyViolation(err, "ticket_types_event_id_fkey") {
		t.Errorf("an unknown event: got %v, want a violation of ticket_types_event_id_fkey", err)
	}
	createTicketType(t, q, ticketTypeIn(other.ID, "Adult")) // another event can use the name
}

func TestGetTicketType_UnknownIDIsErrNoRows(t *testing.T) {
	q := eventdb.New(newPool(t))

	if _, err := q.GetTicketType(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetTicketType: got %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.GetTicketTypeForUpdate(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetTicketTypeForUpdate: got %v, want pgx.ErrNoRows", err)
	}
}

func TestListTicketTypes_OfOneEventInCreationOrder(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e, other := newDraftEvent(t, pool), newDraftEvent(t, pool)
	for _, name := range []string{"Student", "Adult", "Child"} {
		createTicketType(t, q, ticketTypeIn(e.ID, name))
	}
	createTicketType(t, q, ticketTypeIn(other.ID, "Another event's"))

	types, err := q.ListTicketTypes(t.Context(), e.ID)
	if err != nil {
		t.Fatalf("ListTicketTypes: %v", err)
	}
	var names []string
	for _, ticketType := range types {
		names = append(names, ticketType.Name)
	}
	if want := []string{"Student", "Adult", "Child"}; !equalNames(names, want) {
		t.Errorf("got %q, want %q", names, want)
	}
	if none, err := q.ListTicketTypes(t.Context(), uuid.New()); err != nil || len(none) != 0 {
		t.Errorf("unknown event: got %v, %v; want none", none, err)
	}
}

func TestUpdateTicketType_ReplacesColumnsAndChecksTheVersion(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	created := createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))
	createTicketType(t, q, ticketTypeIn(e.ID, "Student"))

	params := eventdb.UpdateTicketTypeParams{ID: created.ID, Version: 1, Name: "Staff",
		Description: new("Venue staff only."), Visibility: "admin"}
	updated, err := q.UpdateTicketType(t.Context(), params)
	if err != nil {
		t.Fatalf("UpdateTicketType: %v", err)
	}
	if updated.Name != params.Name || !equalPtr(updated.Description, params.Description) ||
		updated.Visibility != "admin" || updated.EventID != e.ID || updated.Version != 2 ||
		!updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("got %+v, want the new values, the same event, version 2", updated)
	}

	if _, err := q.UpdateTicketType(t.Context(), params); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("a stale version: got %v, want pgx.ErrNoRows", err)
	}
	unknown := params
	unknown.ID = uuid.New()
	if _, err := q.UpdateTicketType(t.Context(), unknown); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("an unknown id: got %v, want pgx.ErrNoRows", err)
	}
	params.Version, params.Name = 2, "student"
	if _, err := q.UpdateTicketType(t.Context(), params); !postgres.IsUniqueViolation(err, "ticket_types_event_id_name_key") {
		t.Errorf("a taken name: got %v, want a violation of ticket_types_event_id_name_key", err)
	}
}

// Prices go with their ticket type.
func TestDeleteTicketType(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	e := newDraftEvent(t, pool)
	tier := createTier(t, q, tierIn(e.ID, "Floor"))
	adult := createTicketType(t, q, ticketTypeIn(e.ID, "Adult"))
	if _, err := pool.Exec(t.Context(), `INSERT INTO tier_prices (tier_id, ticket_type_id, event_id, price_amount)
		VALUES ($1, $2, $3, 45000)`, tier.ID, adult.ID, e.ID); err != nil {
		t.Fatalf("insert price: %v", err)
	}

	del := func(version int32) (int64, error) {
		return q.DeleteTicketType(t.Context(), eventdb.DeleteTicketTypeParams{ID: adult.ID, Version: version})
	}
	if n, err := del(2); n != 0 || err != nil {
		t.Errorf("a wrong version: got %d, %v; want 0 rows", n, err)
	}
	if n, err := del(1); n != 1 || err != nil {
		t.Errorf("with a price: got %d, %v; want 1 row", n, err)
	}
	if n, err := del(1); n != 0 || err != nil {
		t.Errorf("already deleted: got %d, %v; want 0 rows", n, err)
	}
	var prices int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM tier_prices WHERE tier_id = $1", tier.ID).Scan(&prices); err != nil || prices != 0 {
		t.Errorf("prices of the deleted type: got %d, %v; want 0", prices, err)
	}
}
