package event_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// Who sells a tier's tickets: single tickets, passes, or both (sold_via).

// setSoldVia changes the tier's sold_via through the service and returns the stored tier.
func (p priceTree) setSoldVia(t *testing.T, tier event.Tier, soldVia event.SoldVia) (event.Tier, error) {
	t.Helper()
	return p.tiers.Update(t.Context(), tier.ID, tier.Version, func(in *event.TierInput) error {
		in.SoldVia = soldVia
		return nil
	})
}

// A pass_only tier has no prices of its own: a tier with prices can't become one, and one can't be
// priced. shared keeps its prices, for single tickets.
func TestTierService_PassOnlyTiersHaveNoPrices(t *testing.T) {
	p := newPriceTree(t)
	price := p.addPrice(t, p.tier, p.adult, 50000)

	if _, err := p.setSoldVia(t, p.tier, event.SoldViaPassOnly); !errors.Is(err, event.ErrTierHasPrices) {
		t.Fatalf("pass_only with a price: got %v, want ErrTierHasPrices", err)
	}
	shared, err := p.setSoldVia(t, p.tier, event.SoldViaShared)
	if err != nil || shared.SoldVia != event.SoldViaShared {
		t.Fatalf("shared with a price: got %+v, %v", shared, err)
	}

	if err := p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, price.Version); err != nil {
		t.Fatalf("Delete price: %v", err)
	}
	quota, err := p.setSoldVia(t, shared, event.SoldViaPassOnly)
	if err != nil || quota.SoldVia != event.SoldViaPassOnly {
		t.Fatalf("pass_only without prices: got %+v, %v", quota, err)
	}

	created, err := p.tiers.Create(t.Context(), p.event.ID, event.TierInput{
		Name: "3-day pass", Kind: event.TierStanding, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaPassOnly})
	if err != nil {
		t.Fatalf("Create a pass_only tier: %v", err)
	}
	for _, tier := range []event.Tier{quota, created} {
		_, err := p.prices.Create(t.Context(), tier.ID, event.TierPriceInput{TicketTypeID: p.adult.ID, Amount: new(int64(1))})
		if !errors.Is(err, event.ErrTierPassOnly) {
			t.Errorf("price %s: got %v, want ErrTierPassOnly", tier.Name, err)
		}
	}
	checkPrices(t, p)
}

// A tier sold as whole sections is sold on its own: a pass takes one ticket per event, which
// would split a table.
func TestTierService_WholeSectionsAreSoldAlone(t *testing.T) {
	p := newPriceTree(t)
	in := event.TierInput{Name: "Boxes", Kind: event.TierSeated, SoldAs: event.SoldAsSection, SoldVia: event.SoldViaShared}
	want := []event.FieldError{{Field: "sold_via", Message: "must be single for a tier sold as whole sections: a pass would split them"}}
	var invalid *event.ValidationError
	if _, err := p.tiers.Create(t.Context(), p.event.ID, in); !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("create: got %v, want %v", err, want)
	}
	shared, err := p.setSoldVia(t, p.tier, event.SoldViaShared)
	if err != nil {
		t.Fatalf("shared: %v", err)
	}
	_, err = p.tiers.Update(t.Context(), shared.ID, shared.Version, func(in *event.TierInput) error {
		in.SoldAs = event.SoldAsSection
		return nil
	})
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("update to section: got %v, want %v", err, want)
	}
}

// A tier a pass takes tickets from can't go back to single; switching between pass_only and
// shared is fine, and the pass's row follows (ON UPDATE CASCADE).
func TestTierService_ATierUsedByAPassStaysSoldThroughPasses(t *testing.T) {
	p := newPriceTree(t)
	shared, err := p.setSoldVia(t, p.tier, event.SoldViaShared)
	if err != nil {
		t.Fatalf("shared: %v", err)
	}
	// A pass of the event's series covering it, from this tier: plain SQL until passes are built
	// (M1 step 9b).
	if _, err := p.pool.Exec(t.Context(), `
		WITH s AS (INSERT INTO event_series (name) VALUES ('Duman 2027') RETURNING id),
		     e AS (UPDATE events SET series_id = (SELECT id FROM s) WHERE id = $1 RETURNING id, series_id, currency),
		     pass AS (INSERT INTO passes (series_id, name, kind, currency)
		              SELECT series_id, 'Tour pass', 'standing', currency FROM e RETURNING id, series_id, currency)
		INSERT INTO pass_events (pass_id, event_id, tier_id, series_id, currency, kind, tier_sold_via)
		SELECT pass.id, $1, $2, pass.series_id, pass.currency, 'standing', 'shared' FROM pass`,
		p.event.ID, p.tier.ID); err != nil {
		t.Fatalf("insert a pass: %v", err)
	}

	if _, err := p.setSoldVia(t, shared, event.SoldViaSingle); !errors.Is(err, event.ErrTierUsedByPass) {
		t.Fatalf("single: got %v, want ErrTierUsedByPass", err)
	}
	if _, err := p.setSoldVia(t, shared, event.SoldViaPassOnly); err != nil {
		t.Fatalf("pass_only: %v", err)
	}
	var copied string
	if err := p.pool.QueryRow(t.Context(), `SELECT tier_sold_via FROM pass_events WHERE tier_id = $1`, p.tier.ID).Scan(&copied); err != nil {
		t.Fatalf("read pass_events: %v", err)
	}
	if copied != "pass_only" {
		t.Errorf("pass_events.tier_sold_via: got %s, want pass_only", copied)
	}
}

// sold_via can change until the price is created, so the tier is read again under the event's
// lock: a tier switched to pass_only while the price waited refuses it.
func TestTierPriceServiceCreate_TierSwitchedToPassOnlyMeanwhile(t *testing.T) {
	p := newPriceTree(t)
	change, err := p.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = change.Rollback(t.Context()) }()
	q := eventdb.New(change)
	if _, err := q.GetEventForUpdate(t.Context(), p.event.ID); err != nil { // as TierService.Update does
		t.Fatalf("lock event: %v", err)
	}
	if _, err := q.UpdateTier(t.Context(), eventdb.UpdateTierParams{
		ID: p.tier.ID, Version: 1, Name: p.tier.Name, SoldAs: "seat", SoldVia: "pass_only"}); err != nil {
		t.Fatalf("update tier: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := p.prices.Create(t.Context(), p.tier.ID, event.TierPriceInput{TicketTypeID: p.adult.ID, Amount: new(int64(1))})
		done <- err
	}()
	waitForALockWait(t, p.pool)
	if err := change.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrTierPassOnly) {
		t.Errorf("got %v, want ErrTierPassOnly", err)
	}
	checkPrices(t, p)
}
