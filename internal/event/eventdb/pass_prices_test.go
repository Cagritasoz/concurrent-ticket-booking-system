package eventdb_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

func TestPassPrices_CreateGetListUpdateAndDelete(t *testing.T) {
	q := eventdb.New(newPool(t))
	series := createSeries(t, q, "Festival 2027")
	pass, err := q.CreatePass(t.Context(), standingPass(series.ID, "3-day pass"))
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	if has, err := q.PassHasPrices(t.Context(), pass.ID); err != nil || has {
		t.Errorf("PassHasPrices before any: got %v, %v; want false", has, err)
	}

	adult, err := q.CreatePassPrice(t.Context(), eventdb.CreatePassPriceParams{PassID: pass.ID, Name: "Adult",
		Description: new("Over 18."), PriceAmount: 130000, Visibility: "public"})
	if err != nil {
		t.Fatalf("CreatePassPrice: %v", err)
	}
	if adult.Version != 1 || adult.PriceAmount != 130000 || !adult.UpdatedAt.Equal(adult.CreatedAt) {
		t.Errorf("created: got %+v, want version 1", adult)
	}
	if got, err := q.GetPassPrice(t.Context(), adult.ID); err != nil || got.Name != "Adult" {
		t.Errorf("GetPassPrice: got %+v, %v", got, err)
	}
	if has, err := q.PassHasPrices(t.Context(), pass.ID); err != nil || !has {
		t.Errorf("PassHasPrices with one: got %v, %v; want true", has, err)
	}

	// The name is unique per pass, ignoring case: the constraint the service recognises.
	if _, err := q.CreatePassPrice(t.Context(), eventdb.CreatePassPriceParams{PassID: pass.ID, Name: "ADULT",
		Visibility: "public"}); !postgres.IsUniqueViolation(err, "pass_prices_pass_id_name_key") {
		t.Errorf("a taken name: got %v, want pass_prices_pass_id_name_key", err)
	}
	// Listed in creation order, so "Accessible" after "Adult", though its name sorts first.
	child, err := q.CreatePassPrice(t.Context(), eventdb.CreatePassPriceParams{PassID: pass.ID, Name: "Accessible",
		Visibility: "admin"})
	if err != nil {
		t.Fatalf("CreatePassPrice Accessible: %v", err)
	}
	list, err := q.ListPassPrices(t.Context(), pass.ID)
	if err != nil || len(list) != 2 || list[0].ID != adult.ID || list[1].ID != child.ID {
		t.Errorf("ListPassPrices: got %+v, %v; want Adult, Accessible", list, err)
	}

	updated, err := q.UpdatePassPrice(t.Context(), eventdb.UpdatePassPriceParams{ID: adult.ID, Version: 1,
		Name: "Adult (early)", PriceAmount: 110000, Visibility: "admin"})
	if err != nil || updated.Version != 2 || updated.Name != "Adult (early)" || updated.Description != nil ||
		updated.PriceAmount != 110000 || updated.Visibility != "admin" {
		t.Errorf("UpdatePassPrice: got %+v, %v", updated, err)
	}
	if _, err := q.UpdatePassPrice(t.Context(), eventdb.UpdatePassPriceParams{ID: adult.ID, Version: 1,
		Name: "X", Visibility: "public"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("UpdatePassPrice at an old version: got %v, want pgx.ErrNoRows", err)
	}

	if n, err := q.DeletePassPrice(t.Context(), eventdb.DeletePassPriceParams{ID: adult.ID, Version: 1}); n != 0 || err != nil {
		t.Errorf("DeletePassPrice at an old version: got %d, %v; want 0", n, err)
	}
	if n, err := q.DeletePassPrice(t.Context(), eventdb.DeletePassPriceParams{ID: adult.ID, Version: 2}); n != 1 || err != nil {
		t.Errorf("DeletePassPrice: got %d, %v; want 1", n, err)
	}

	// Deleting the pass deletes its options.
	if _, err := q.DeletePass(t.Context(), eventdb.DeletePassParams{ID: pass.ID, Version: 1}); err != nil {
		t.Fatalf("DeletePass: %v", err)
	}
	if _, err := q.GetPassPrice(t.Context(), child.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("option of a deleted pass: got %v, want pgx.ErrNoRows", err)
	}
}
