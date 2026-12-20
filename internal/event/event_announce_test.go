package event_test

import (
	"errors"
	"reflect"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// Announcing (M1 step 10): a confirmed event becomes public once every ticket can be sold and
// fits the room.

// announceTree is a coverTree with an event of the series confirmed by the venue, the services to
// set up what it sells, and its layout's standing section (Floor, 500).
type announceTree struct {
	coverTree
	prices  *event.TierPriceService
	tickets *event.TicketService
	adult   event.TicketType
	floor   event.Section
	event   event.Event
}

func newAnnounceTree(t *testing.T) announceTree {
	t.Helper()
	a := announceTree{coverTree: newCoverTree(t)}
	a.prices, a.tickets = event.NewTierPriceService(a.pool), event.NewTicketService(a.pool)
	sections, err := a.sections.List(t.Context(), a.layout.ID)
	if err != nil || len(sections) != 1 {
		t.Fatalf("List sections: got %v, %v; want the Floor", sections, err)
	}
	a.floor = sections[0]
	a.event = a.addShow(t, a.layout.ID, "Friday", 14)
	if a.adult, err = event.NewTicketTypeService(a.pool).Create(t.Context(), a.event.ID, typeNamed("Adult")); err != nil {
		t.Fatalf("Create ticket type: %v", err)
	}
	return a
}

// confirm submits and confirms the event through the service and returns its version.
func (a announceTree) confirm(t *testing.T) int {
	t.Helper()
	if _, err := a.events.Submit(t.Context(), a.event.ID, 1); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := a.events.Confirm(t.Context(), a.event.ID, 2); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	return 3
}

func (a announceTree) price(t *testing.T, tier event.Tier) {
	t.Helper()
	if _, err := a.prices.Create(t.Context(), tier.ID, event.TierPriceInput{TicketTypeID: a.adult.ID, Amount: new(int64(45000))}); err != nil {
		t.Fatalf("price %s: %v", tier.Name, err)
	}
}

func (a announceTree) places(t *testing.T, tier event.Tier, places int) {
	t.Helper()
	if _, err := a.tickets.SetPlaces(t.Context(), tier.ID, a.floor.ID, &places); err != nil {
		t.Fatalf("SetPlaces %d of %s: %v", places, tier.Name, err)
	}
}

func (a announceTree) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := a.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestEventServiceAnnounce_MakesAReadyEventPublic(t *testing.T) {
	a := newAnnounceTree(t)
	floor := a.addTier(t, a.event, "Floor", event.TierStanding, event.SoldViaSingle)
	quota := a.addTier(t, a.event, "Quota", event.TierStanding, event.SoldViaPassOnly)
	a.price(t, floor)
	a.places(t, floor, 300)
	a.places(t, quota, 200) // with Floor's 300, exactly the section's 500
	a.cover(t, a.addPass(t, standingPass("3-day pass")), a.event, quota)
	a.exec(t, "UPDATE halls SET capacity = 500 WHERE id = $1", a.hall.ID) // exactly the tickets
	version := a.confirm(t)

	got, err := a.events.Announce(t.Context(), a.event.ID, version)
	if err != nil {
		t.Fatalf("Announce: %v", err)
	}
	if got.Status != event.EventAnnounced || got.Version != version+1 || got.AnnouncedAt == nil || got.ConfirmedAt == nil {
		t.Errorf("Announce: got %+v; want announced, the next version, with confirmed_at and announced_at", got)
	}
}

// An event needs tickets: without tiers, or with tiers that have no seats or places, it has nothing
// to sell. The empty tiers aren't listed then, as they would only repeat it. A hall without a
// capacity isn't checked.
func TestEventServiceAnnounce_NeedsTickets(t *testing.T) {
	a := newAnnounceTree(t)
	version := a.confirm(t)
	noTickets := []string{"no tickets: give its tiers seats or places"}

	_, err := a.events.Announce(t.Context(), a.event.ID, version)
	var notReady *event.AnnounceError
	if !errors.As(err, &notReady) || !reflect.DeepEqual(notReady.Problems(), noTickets) {
		t.Fatalf("Announce without tiers: got %#v, want NoTickets only", err)
	}
	if got, want := err.Error(), "event isn't ready to announce: no tickets: give its tiers seats or places"; got != want {
		t.Errorf("message:\n got  %s\n want %s", got, want)
	}

	floor := a.addTier(t, a.event, "Floor", event.TierStanding, event.SoldViaSingle)
	a.price(t, floor)
	_, err = a.events.Announce(t.Context(), a.event.ID, version)
	if !errors.As(err, &notReady) || !reflect.DeepEqual(notReady.Problems(), noTickets) {
		t.Errorf("Announce with an empty tier: got %#v, want NoTickets only", err)
	}

	a.places(t, floor, 1)
	if _, err := a.events.Announce(t.Context(), a.event.ID, version); err != nil {
		t.Errorf("Announce with one ticket: %v", err)
	}
}

func TestEventServiceAnnounce_ListsEveryProblemAndStoresNothing(t *testing.T) {
	a := newAnnounceTree(t)
	floor := a.addTier(t, a.event, "Floor", event.TierStanding, event.SoldViaSingle)
	vip := a.addTier(t, a.event, "VIP", event.TierStanding, event.SoldViaSingle)
	box := a.addTier(t, a.event, "Box", event.TierStanding, event.SoldViaShared)
	quota := a.addTier(t, a.event, "Quota", event.TierStanding, event.SoldViaPassOnly)
	covered := a.addTier(t, a.event, "Covered", event.TierStanding, event.SoldViaPassOnly)
	empty := a.addTier(t, a.event, "Empty", event.TierStanding, event.SoldViaSingle)
	a.price(t, floor)
	a.price(t, empty)
	a.places(t, floor, 260)
	for _, tier := range []event.Tier{vip, box, quota, covered} {
		a.places(t, tier, 10) // 300 tickets in all
	}
	a.cover(t, a.addPass(t, standingPass("3-day pass")), a.event, covered)
	// Made smaller behind the services' backs: a layout set back to draft, changed and activated
	// again, and a hall whose capacity was lowered.
	a.exec(t, "UPDATE sections SET capacity = 200 WHERE id = $1", a.floor.ID)
	a.exec(t, "UPDATE halls SET capacity = 250 WHERE id = $1", a.hall.ID)
	version := a.confirm(t)
	confirmed := getEvent(t, a.eventTree, a.event.ID)

	_, err := a.events.Announce(t.Context(), a.event.ID, version)
	var notReady *event.AnnounceError
	if !errors.As(err, &notReady) {
		t.Fatalf("Announce: got %v, want an *AnnounceError", err)
	}
	want := &event.AnnounceError{
		EmptyTiers:          []string{"Empty"},
		UnpricedTiers:       []string{"VIP", "Box"},
		UnusedPassOnlyTiers: []string{"Quota"},
		OverfullSections:    []event.OverfullSection{{Name: "Floor", Overfull: event.Overfull{Capacity: 200, Tickets: 300}}},
		HallOverCapacity:    &event.Overfull{Capacity: 250, Tickets: 300},
	}
	if !reflect.DeepEqual(notReady, want) {
		t.Errorf("Announce:\n got  %+v\n want %+v", notReady, want)
	}
	if got, want := err.Error(), "event isn't ready to announce: tiers without tickets: Empty; tiers without a price: VIP, Box; "+
		"pass_only tiers no pass uses: Quota; Floor holds 200 but has 300 tickets; "+
		"the hall holds 250 but the event has 300 tickets"; got != want {
		t.Errorf("message:\n got  %s\n want %s", got, want)
	}
	checkEventUnchanged(t, a.events, confirmed)

	// Fixed one by one, through the services: a confirmed event's tiers still change.
	a.price(t, vip)
	a.price(t, box)
	a.cover(t, a.addPass(t, standingPass("Weekend pass")), a.event, quota)
	if err := a.tiers.Delete(t.Context(), empty.ID, empty.Version); err != nil {
		t.Fatalf("Delete the empty tier: %v", err)
	}
	a.places(t, floor, 160) // 200 in all: exactly the section's capacity, under the hall's
	if _, err := a.events.Announce(t.Context(), a.event.ID, version); err != nil {
		t.Errorf("Announce once fixed: %v", err)
	}
}

func TestEventServiceAnnounce_RefusalsStoreNothing(t *testing.T) {
	a := newAnnounceTree(t)

	if _, err := a.events.Announce(t.Context(), uuid.New(), 1); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("unknown event: got %v, want ErrEventNotFound", err)
	}
	_, err := a.events.Announce(t.Context(), a.event.ID, 1)
	checkRefused(t, err, event.EventAnnounce, event.EventDraft)
	checkEventUnchanged(t, a.events, a.event)
	for i, status := range []event.EventStatus{event.EventSubmitted, event.EventAnnounced, event.EventCancelled} {
		e := eventWith(t, a.eventTree, status, false, 20+i)
		_, err := a.events.Announce(t.Context(), e.ID, 2)
		checkRefused(t, err, event.EventAnnounce, status)
	}
	version := a.confirm(t)
	if _, err := a.events.Announce(t.Context(), a.event.ID, version-1); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("stale version: got %v, want ErrVersionMismatch", err)
	}

	started := eventWith(t, a.eventTree, event.EventConfirmed, true, 3)
	started = getEvent(t, a.eventTree, started.ID)
	if _, err := a.events.Announce(t.Context(), started.ID, started.Version); !errors.Is(err, event.ErrEventStarted) {
		t.Errorf("started event: got %v, want ErrEventStarted", err)
	}
	checkEventUnchanged(t, a.events, started)
}

// A tier's last price is deleted while the announce waits for the event's lock: the checks run
// after the lock, so they see the deletion and refuse.
func TestEventServiceAnnounce_ChecksWhatIsTrueOnceLocked(t *testing.T) {
	a := newAnnounceTree(t)
	floor := a.addTier(t, a.event, "Floor", event.TierStanding, event.SoldViaSingle)
	a.price(t, floor)
	a.places(t, floor, 100)
	version := a.confirm(t)
	ctx := t.Context()

	tx, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM events WHERE id = $1 FOR UPDATE", a.event.ID); err != nil { // as lockTicketSetup
		t.Fatalf("lock event: %v", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM tier_prices WHERE tier_id = $1", floor.ID); err != nil {
		t.Fatalf("delete price: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := a.events.Announce(ctx, a.event.ID, version)
		done <- err
	}()
	waitForALockWait(t, a.pool)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	var notReady *event.AnnounceError
	if err := <-done; !errors.As(err, &notReady) || !reflect.DeepEqual(notReady.UnpricedTiers, []string{"Floor"}) {
		t.Errorf("Announce: got %v, want an *AnnounceError naming Floor", err)
	}
}

// The layout is checked rather than assumed: a confirmed event's layout can't be deactivated
// through the services, but announcing still refuses one that isn't active.
func TestEventServiceAnnounce_NeedsAnActiveLayout(t *testing.T) {
	a := newAnnounceTree(t)
	version := a.confirm(t)
	a.exec(t, "UPDATE layouts SET status = 'draft', version = version + 1 WHERE id = $1", a.layout.ID)
	confirmed := getEvent(t, a.eventTree, a.event.ID)

	if _, err := a.events.Announce(t.Context(), a.event.ID, version); !errors.Is(err, event.ErrLayoutNotActive) {
		t.Errorf("Announce: got %v, want ErrLayoutNotActive", err)
	}
	checkEventUnchanged(t, a.events, confirmed)
}

// The hall's capacity is lowered while the announce waits for the hall's lock: the announce
// checks the new capacity.
func TestEventServiceAnnounce_WaitsForAHallChangeInProgress(t *testing.T) {
	a := newAnnounceTree(t)
	floor := a.addTier(t, a.event, "Floor", event.TierStanding, event.SoldViaSingle)
	a.price(t, floor)
	a.places(t, floor, 300)
	version := a.confirm(t)
	ctx := t.Context()

	tx, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE halls SET capacity = 250, version = version + 1 WHERE id = $1", a.hall.ID); err != nil {
		t.Fatalf("lower the hall's capacity: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := a.events.Announce(ctx, a.event.ID, version)
		done <- err
	}()
	waitForALockWait(t, a.pool)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	var notReady *event.AnnounceError
	if err := <-done; !errors.As(err, &notReady) ||
		!reflect.DeepEqual(notReady.HallOverCapacity, &event.Overfull{Capacity: 250, Tickets: 300}) {
		t.Errorf("Announce: got %v, want an *AnnounceError with the hall over its capacity", err)
	}
}
