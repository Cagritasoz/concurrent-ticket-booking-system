package eventdb_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// standingPass is a valid standing pass of the series.
func standingPass(seriesID uuid.UUID, name string) eventdb.CreatePassParams {
	return eventdb.CreatePassParams{SeriesID: seriesID, Name: name, Kind: "standing", Currency: "TRY"}
}

func TestPasses_CreateGetListUpdateAndDelete(t *testing.T) {
	q := eventdb.New(newPool(t))
	series := createSeries(t, q, "Festival 2027")

	seated := eventdb.CreatePassParams{SeriesID: series.ID, Name: "Season", Description: new("Every match."),
		Kind: "seated", SeatSelection: new("same_seat"), Currency: "TRY", PerCustomerLimit: new(int32(4))}
	created, err := q.CreatePass(t.Context(), seated)
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	if created.Status != "draft" || created.Version != 1 || *created.SeatSelection != "same_seat" ||
		created.AnnouncedAt != nil || created.CancelledAt != nil || !created.UpdatedAt.Equal(created.CreatedAt) {
		t.Errorf("created: got %+v, want a draft at version 1", created)
	}
	got, err := q.GetPass(t.Context(), created.ID)
	if err != nil || got.ID != created.ID || got.Name != "Season" {
		t.Errorf("GetPass: got %+v, %v", got, err)
	}

	// Listed by name ignoring case; another series' passes aren't.
	for _, name := range []string{"b-pass", "A-pass"} {
		if _, err := q.CreatePass(t.Context(), standingPass(series.ID, name)); err != nil {
			t.Fatalf("CreatePass %s: %v", name, err)
		}
	}
	other := createSeries(t, q, "Other")
	if _, err := q.CreatePass(t.Context(), standingPass(other.ID, "A-pass")); err != nil {
		t.Fatalf("CreatePass in another series: %v", err)
	}
	list, err := q.ListPasses(t.Context(), series.ID)
	if err != nil {
		t.Fatalf("ListPasses: %v", err)
	}
	var names []string
	for _, p := range list {
		names = append(names, p.Name)
	}
	if len(names) != 3 || names[0] != "A-pass" || names[1] != "b-pass" || names[2] != "Season" {
		t.Errorf("ListPasses: got %v, want A-pass, b-pass, Season", names)
	}

	updated, err := q.UpdatePass(t.Context(), eventdb.UpdatePassParams{ID: created.ID, Version: 1,
		Name: "Season ticket", Currency: "EUR"})
	if err != nil || updated.Version != 2 || updated.Name != "Season ticket" || updated.Currency != "EUR" ||
		updated.Description != nil || updated.PerCustomerLimit != nil || updated.Kind != "seated" {
		t.Errorf("UpdatePass: got %+v, %v", updated, err)
	}
	if _, err := q.UpdatePass(t.Context(), eventdb.UpdatePassParams{ID: created.ID, Version: 1,
		Name: "X", Currency: "TRY"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("UpdatePass at an old version: got %v, want pgx.ErrNoRows", err)
	}

	if n, err := q.DeletePass(t.Context(), eventdb.DeletePassParams{ID: created.ID, Version: 1}); n != 0 || err != nil {
		t.Errorf("DeletePass at an old version: got %d, %v; want 0", n, err)
	}
	if n, err := q.DeletePass(t.Context(), eventdb.DeletePassParams{ID: created.ID, Version: 2}); n != 1 || err != nil {
		t.Errorf("DeletePass: got %d, %v; want 1", n, err)
	}
	if _, err := q.GetPass(t.Context(), created.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetPass after delete: got %v, want pgx.ErrNoRows", err)
	}
}

// The constraints the service recognises by name.
func TestCreatePass_ConstraintNames(t *testing.T) {
	q := eventdb.New(newPool(t))
	series := createSeries(t, q, "Festival 2027")
	if _, err := q.CreatePass(t.Context(), standingPass(series.ID, "3-day pass")); err != nil {
		t.Fatalf("CreatePass: %v", err)
	}

	if _, err := q.CreatePass(t.Context(), standingPass(series.ID, "3-DAY PASS")); !postgres.IsUniqueViolation(err, "passes_series_id_name_key") {
		t.Errorf("a taken name: got %v, want passes_series_id_name_key", err)
	}
	if _, err := q.CreatePass(t.Context(), standingPass(uuid.New(), "X")); !postgres.IsForeignKeyViolation(err, "passes_series_id_fkey") {
		t.Errorf("an unknown series: got %v, want passes_series_id_fkey", err)
	}
	seatedWithout := standingPass(series.ID, "Y")
	seatedWithout.Kind = "seated"
	if _, err := q.CreatePass(t.Context(), seatedWithout); !postgres.IsCheckViolation(err, "passes_seat_selection_only_seated") {
		t.Errorf("a seated pass without seat_selection: got %v, want passes_seat_selection_only_seated", err)
	}
}

func TestListPasses_UnknownSeriesIsEmpty(t *testing.T) {
	q := eventdb.New(newPool(t))
	list, err := q.ListPasses(t.Context(), uuid.New())
	if err != nil || len(list) != 0 {
		t.Errorf("got %v, %v; want an empty list", list, err)
	}
}
