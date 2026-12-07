package event_test

import (
	"errors"
	"testing"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// What passes block elsewhere: the event a pass covers, the tier its tickets come from, and the
// pass's own currency.

// changeEvent updates the event through the service and returns the error.
func (c coverTree) changeEvent(t *testing.T, ev event.Event, change func(in *event.EventInput)) error {
	t.Helper()
	current, err := c.events.Get(t.Context(), ev.ID)
	if err != nil {
		t.Fatalf("Get event: %v", err)
	}
	_, err = c.events.Update(t.Context(), ev.ID, current.Version, func(in *event.EventInput) error { change(in); return nil })
	return err
}

func TestPasses_KeepTheirEventsInSeriesAndCurrency(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	sat := c.addShow(t, c.layout.ID, "Saturday", 13)
	friQuota := c.addTier(t, fri, "Quota", event.TierStanding, event.SoldViaPassOnly)
	pass := c.addPass(t, standingPass("3-day pass"))
	c.cover(t, pass, fri, friQuota)
	other := addSeries(t, event.NewSeriesService(c.pool), "Other")

	for name, change := range map[string]func(in *event.EventInput){
		"out of the series":   func(in *event.EventInput) { in.SeriesID = nil },
		"to another series":   func(in *event.EventInput) { in.SeriesID = &other.ID },
		"to another currency": func(in *event.EventInput) { in.Currency = "EUR" },
	} {
		if err := c.changeEvent(t, fri, change); !errors.Is(err, event.ErrEventHasPasses) {
			t.Errorf("move a covered event %s: got %v, want ErrEventHasPasses", name, err)
		}
	}
	if err := c.events.Delete(t.Context(), fri.ID, 1); !errors.Is(err, event.ErrEventHasPasses) {
		t.Errorf("delete a covered event: got %v, want ErrEventHasPasses", err)
	}
	// Its other changes go through.
	if err := c.changeEvent(t, fri, func(in *event.EventInput) { in.Name = "Friday night" }); err != nil {
		t.Errorf("rename a covered event: %v", err)
	}

	// Another pass's event isn't held: Saturday isn't covered.
	if err := c.changeEvent(t, sat, func(in *event.EventInput) { in.Currency = "EUR" }); err != nil {
		t.Errorf("change the currency of an event no pass covers: %v", err)
	}
	if err := c.events.Delete(t.Context(), sat.ID, 2); err != nil {
		t.Errorf("delete an event no pass covers: %v", err)
	}

	// Taken out of the pass, Friday is free again.
	if err := c.covers.Delete(t.Context(), pass.ID, fri.ID, 1); err != nil {
		t.Fatalf("take Friday out of the pass: %v", err)
	}
	if err := c.changeEvent(t, fri, func(in *event.EventInput) { in.SeriesID = nil }); err != nil {
		t.Errorf("move Friday out of the series once no pass covers it: %v", err)
	}
}

func TestPasses_KeepASameSeatPassEventsInOneLayout(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	sat := c.addShow(t, c.layout.ID, "Saturday", 13)
	friSeat := c.addTier(t, fri, "Season", event.TierSeated, event.SoldViaPassOnly)
	satSeat := c.addTier(t, sat, "Season", event.TierSeated, event.SoldViaPassOnly)
	season := c.addPass(t, event.PassInput{Name: "Season", Kind: event.TierSeated, SeatSelection: new(event.SameSeat), Currency: "TRY"})
	subscription := c.addPass(t, event.PassInput{Name: "Subscription", Kind: event.TierSeated,
		SeatSelection: new(event.PerEvent), Currency: "TRY"})
	c.cover(t, season, fri, friSeat)
	c.cover(t, subscription, sat, satSeat)
	toTheatre := func(in *event.EventInput) { in.LayoutID = c.theatre.ID }

	if err := c.changeEvent(t, fri, toTheatre); !errors.Is(err, event.ErrEventInSameSeatPass) {
		t.Errorf("move an event of a same_seat pass: got %v, want ErrEventInSameSeatPass", err)
	}
	// A per_event pass picks a seat in each event: its events move freely.
	if err := c.changeEvent(t, sat, toTheatre); err != nil {
		t.Errorf("move an event of a per_event pass: %v", err)
	}
}

func TestPasses_KeepTheirTiers(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	quota := c.addTier(t, fri, "Quota", event.TierStanding, event.SoldViaPassOnly)
	spare := c.addTier(t, fri, "Spare", event.TierStanding, event.SoldViaPassOnly)
	pass := c.addPass(t, standingPass("3-day pass"))
	c.cover(t, pass, fri, quota)

	if err := c.tiers.Delete(t.Context(), quota.ID, 1); !errors.Is(err, event.ErrTierInPass) {
		t.Errorf("delete a pass's tier: got %v, want ErrTierInPass", err)
	}
	if err := c.tiers.Delete(t.Context(), spare.ID, 1); err != nil {
		t.Errorf("delete a tier no pass uses: %v", err)
	}
	// Once the pass takes its tickets from elsewhere, the tier goes.
	if _, err := c.covers.Update(t.Context(), pass.ID, fri.ID, 1, setTier(c.addTier(t, fri, "New", event.TierStanding,
		event.SoldViaShared).ID)); err != nil {
		t.Fatalf("give the pass another tier: %v", err)
	}
	if err := c.tiers.Delete(t.Context(), quota.ID, 1); err != nil {
		t.Errorf("delete the old tier: %v", err)
	}
}

func TestPasses_KeepTheirCurrency(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	quota := c.addTier(t, fri, "Quota", event.TierStanding, event.SoldViaPassOnly)
	prices := event.NewPassPriceService(c.pool)
	toEuro := func(in *event.PassInput) error { in.Currency = "EUR"; return nil }

	priced := c.addPass(t, standingPass("Priced"))
	if _, err := prices.Create(t.Context(), priced.ID, adultPrice(130000)); err != nil {
		t.Fatalf("Create price: %v", err)
	}
	if _, err := c.passes.Update(t.Context(), priced.ID, 1, toEuro); !errors.Is(err, event.ErrPassHasPrices) {
		t.Errorf("change the currency of a pass with prices: got %v, want ErrPassHasPrices", err)
	}
	if _, err := c.passes.Update(t.Context(), priced.ID, 1, func(in *event.PassInput) error { in.Name = "Priced pass"; return nil }); err != nil {
		t.Errorf("rename a pass with prices: %v", err)
	}
	covering := c.addPass(t, standingPass("Covering"))
	c.cover(t, covering, fri, quota)
	if _, err := c.passes.Update(t.Context(), covering.ID, 1, toEuro); !errors.Is(err, event.ErrPassHasEvents) {
		t.Errorf("change the currency of a pass with events: got %v, want ErrPassHasEvents", err)
	}
	// Its other changes go through, and an empty pass changes its currency.
	if _, err := c.passes.Update(t.Context(), covering.ID, 1, func(in *event.PassInput) error { in.Name = "Weekend"; return nil }); err != nil {
		t.Errorf("rename a pass with events: %v", err)
	}
	empty := c.addPass(t, standingPass("Empty"))
	if _, err := c.passes.Update(t.Context(), empty.ID, 1, toEuro); err != nil {
		t.Errorf("change the currency of an empty pass: %v", err)
	}
}

// A pass gains the event while a change of the event's currency waits for the event's lock: the
// change sees the pass and is refused, so a pass is never left covering an event in another
// currency.
func TestPasses_AnEventCoveredWhileAChangeWaitsKeepsItsCurrency(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	quota := c.addTier(t, fri, "Quota", event.TierStanding, event.SoldViaPassOnly)
	pass := c.addPass(t, standingPass("3-day pass"))

	cover, err := c.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = cover.Rollback(t.Context()) }()
	q := eventdb.New(cover)
	if _, err := q.GetPassForUpdate(t.Context(), pass.ID); err != nil { // as PassEventService.Create does
		t.Fatalf("lock pass: %v", err)
	}
	if _, err := q.GetEventForShare(t.Context(), fri.ID); err != nil {
		t.Fatalf("lock event: %v", err)
	}
	if _, err := q.CreatePassEvent(t.Context(), eventdb.CreatePassEventParams{PassID: pass.ID, EventID: fri.ID,
		TierID: quota.ID, SeriesID: c.series.ID, Currency: "TRY", Kind: "standing", TierSoldVia: "pass_only"}); err != nil {
		t.Fatalf("cover: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := c.events.Update(t.Context(), fri.ID, 1, func(in *event.EventInput) error { in.Currency = "EUR"; return nil })
		done <- err
	}()
	waitForALockWait(t, c.pool)
	if err := cover.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrEventHasPasses) {
		t.Errorf("got %v, want ErrEventHasPasses", err)
	}
}

// The same with a same_seat pass and a move to another layout, which no foreign key refuses: the
// service's check runs with the event locked, after the pass's change commits.
func TestPasses_AnEventCoveredWhileAMoveWaitsKeepsItsLayout(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	seat := c.addTier(t, fri, "Season", event.TierSeated, event.SoldViaPassOnly)
	season := c.addPass(t, event.PassInput{Name: "Season", Kind: event.TierSeated, SeatSelection: new(event.SameSeat), Currency: "TRY"})

	cover, err := c.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = cover.Rollback(t.Context()) }()
	q := eventdb.New(cover)
	if _, err := q.GetPassForUpdate(t.Context(), season.ID); err != nil {
		t.Fatalf("lock pass: %v", err)
	}
	if _, err := q.GetEventForShare(t.Context(), fri.ID); err != nil {
		t.Fatalf("lock event: %v", err)
	}
	if _, err := q.CreatePassEvent(t.Context(), eventdb.CreatePassEventParams{PassID: season.ID, EventID: fri.ID,
		TierID: seat.ID, SeriesID: c.series.ID, Currency: "TRY", Kind: "seated", TierSoldVia: "pass_only"}); err != nil {
		t.Fatalf("cover: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := c.events.Update(t.Context(), fri.ID, 1, func(in *event.EventInput) error { in.LayoutID = c.theatre.ID; return nil })
		done <- err
	}()
	waitForALockWait(t, c.pool)
	if err := cover.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrEventInSameSeatPass) {
		t.Errorf("got %v, want ErrEventInSameSeatPass", err)
	}
	if got, err := c.events.Get(t.Context(), fri.ID); err != nil || got.LayoutID != c.layout.ID {
		t.Errorf("Friday: got %+v, %v; want it still in Concert", got, err)
	}
}
