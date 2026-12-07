package event_test

import (
	"errors"
	"reflect"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// coverTree is a series, its passes, and events of the hall to cover: the event tree's active
// layout "Concert" and a second active layout "Theatre", each with a standing section.
type coverTree struct {
	eventTree
	tiers   *event.TierService
	passes  *event.PassService
	covers  *event.PassEventService
	series  event.Series
	theatre event.Layout
}

func newCoverTree(t *testing.T) coverTree {
	t.Helper()
	tree := newEventTree(t)
	c := coverTree{eventTree: tree, tiers: event.NewTierService(tree.pool), passes: event.NewPassService(tree.pool),
		covers: event.NewPassEventService(tree.pool), series: addSeries(t, event.NewSeriesService(tree.pool), "Festival 2027")}
	theatre, err := tree.layouts.Create(t.Context(), tree.hall.ID, event.LayoutInput{Name: "Theatre"})
	if err != nil {
		t.Fatalf("Create layout: %v", err)
	}
	if _, err := tree.sections.Create(t.Context(), theatre.ID, floor("Floor")); err != nil {
		t.Fatalf("Create section: %v", err)
	}
	if c.theatre, err = tree.layouts.Activate(t.Context(), theatre.ID, theatre.Version); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	return c
}

// addShow creates an event of the series in the layout, sold in TRY.
func (c coverTree) addShow(t *testing.T, layoutID uuid.UUID, name string, day int) event.Event {
	t.Helper()
	in := show(layoutID, name, day)
	in.SeriesID = &c.series.ID
	return addEvent(t, c.eventTree, in)
}

// addTier creates a tier of the event.
func (c coverTree) addTier(t *testing.T, ev event.Event, name string, kind event.TierKind, soldVia event.SoldVia) event.Tier {
	t.Helper()
	tier, err := c.tiers.Create(t.Context(), ev.ID, event.TierInput{Name: name, Kind: kind, SoldAs: event.SoldAsSeat, SoldVia: soldVia})
	if err != nil {
		t.Fatalf("Create tier %q: %v", name, err)
	}
	return tier
}

func (c coverTree) addPass(t *testing.T, in event.PassInput) event.Pass {
	t.Helper()
	p, err := c.passes.Create(t.Context(), c.series.ID, in)
	if err != nil {
		t.Fatalf("Create pass %q: %v", in.Name, err)
	}
	return p
}

func (c coverTree) cover(t *testing.T, pass event.Pass, ev event.Event, tier event.Tier) event.PassEvent {
	t.Helper()
	pe, err := c.covers.Create(t.Context(), pass.ID, event.PassEventInput{EventID: ev.ID, TierID: tier.ID})
	if err != nil {
		t.Fatalf("cover %s: %v", ev.Name, err)
	}
	return pe
}

// setTier is a change to another tier.
func setTier(id uuid.UUID) func(*uuid.UUID) error {
	return func(tierID *uuid.UUID) error { *tierID = id; return nil }
}

// checkCovered fails the test unless the pass covers exactly want, in order.
func checkCovered(t *testing.T, c coverTree, passID uuid.UUID, want ...event.PassEvent) {
	t.Helper()
	got, err := c.covers.List(t.Context(), passID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 || len(want) != 0 {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("covered events:\n got %+v\nwant %+v", got, want)
		}
	}
}

func TestPassEventService_CreateGetListUpdateAndDelete(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	sat := c.addShow(t, c.layout.ID, "Saturday", 13)
	friQuota := c.addTier(t, fri, "3-day pass", event.TierStanding, event.SoldViaPassOnly)
	satQuota := c.addTier(t, sat, "3-day pass", event.TierStanding, event.SoldViaPassOnly)
	satDay := c.addTier(t, sat, "Day ticket", event.TierStanding, event.SoldViaShared)
	pass := c.addPass(t, standingPass("3-day pass"))
	checkCovered(t, c, pass.ID)

	// Saturday first: the list is by the events' start time.
	satRow := c.cover(t, pass, sat, satQuota)
	want := event.PassEvent{PassID: pass.ID, EventID: sat.ID, TierID: satQuota.ID, Version: 1,
		CreatedAt: satRow.CreatedAt, UpdatedAt: satRow.CreatedAt}
	if !reflect.DeepEqual(satRow, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", satRow, want)
	}
	friRow := c.cover(t, pass, fri, friQuota)
	if got, err := c.covers.Get(t.Context(), pass.ID, sat.ID); err != nil || !reflect.DeepEqual(got, satRow) {
		t.Errorf("Get: got %+v, %v; want what Create returned", got, err)
	}
	checkCovered(t, c, pass.ID, friRow, satRow)

	// Saturday's ticket now comes from the tier shared with day tickets.
	updated, err := c.covers.Update(t.Context(), pass.ID, sat.ID, 1, setTier(satDay.ID))
	if err != nil || updated.TierID != satDay.ID || updated.Version != 2 {
		t.Errorf("Update: got %+v, %v; want the day tier at version 2", updated, err)
	}

	if err := c.covers.Delete(t.Context(), pass.ID, fri.ID, 1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := c.covers.Get(t.Context(), pass.ID, fri.ID); !errors.Is(err, event.ErrPassEventNotFound) {
		t.Errorf("Get after Delete: got %v, want ErrPassEventNotFound", err)
	}
	checkCovered(t, c, pass.ID, updated)

	// Deleting the pass takes it out of its events.
	if err := c.passes.Delete(t.Context(), pass.ID, 1); err != nil {
		t.Fatalf("Delete pass: %v", err)
	}
	if _, err := c.covers.Get(t.Context(), pass.ID, sat.ID); !errors.Is(err, event.ErrPassEventNotFound) {
		t.Errorf("row of a deleted pass: got %v, want ErrPassEventNotFound", err)
	}
}

func TestPassEventService_Refusals(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	sat := c.addShow(t, c.layout.ID, "Saturday", 13)
	alone := addEvent(t, c.eventTree, show(c.layout.ID, "In no series", 14))
	euroIn := show(c.layout.ID, "In euros", 15)
	euroIn.SeriesID, euroIn.Currency = &c.series.ID, "EUR"
	euro := addEvent(t, c.eventTree, euroIn)
	cancelled := c.addShow(t, c.layout.ID, "Cancelled", 16)
	setStatus(t, c.eventTree, cancelled.ID, event.EventCancelled)
	other := addSeries(t, event.NewSeriesService(c.pool), "Other")
	inOtherIn := show(c.layout.ID, "Other series", 17)
	inOtherIn.SeriesID = &other.ID
	inOther := addEvent(t, c.eventTree, inOtherIn)

	friQuota := c.addTier(t, fri, "Quota", event.TierStanding, event.SoldViaPassOnly)
	friSingle := c.addTier(t, fri, "Single", event.TierStanding, event.SoldViaSingle)
	friSeated := c.addTier(t, fri, "Seated", event.TierSeated, event.SoldViaPassOnly)
	satQuota := c.addTier(t, sat, "Quota", event.TierStanding, event.SoldViaPassOnly)
	pass := c.addPass(t, standingPass("3-day pass"))
	friRow := c.cover(t, pass, fri, friQuota)

	create := func(passID, eventID, tierID uuid.UUID) error {
		_, err := c.covers.Create(t.Context(), passID, event.PassEventInput{EventID: eventID, TierID: tierID})
		return err
	}
	update := func(eventID uuid.UUID, version int, change func(*uuid.UUID) error) error {
		_, err := c.covers.Update(t.Context(), pass.ID, eventID, version, change)
		return err
	}
	field := func(name, message string) error {
		return &event.ValidationError{Fields: []event.FieldError{{Field: name, Message: message}}}
	}
	boom := errors.New("boom")
	const notThisEvents = "no tier of this event has this id"

	for _, tc := range []struct {
		name      string
		got, want error
	}{
		{"nothing set", create(pass.ID, uuid.Nil(), uuid.Nil()), &event.ValidationError{Fields: []event.FieldError{
			{Field: "event_id", Message: "is required"}, {Field: "tier_id", Message: "is required"}}}},
		{"an unknown pass", create(uuid.New(), sat.ID, satQuota.ID), event.ErrPassNotFound},
		{"an unknown event", create(pass.ID, uuid.New(), satQuota.ID), field("event_id", "no event has this id")},
		{"an event in no series", create(pass.ID, alone.ID, satQuota.ID), field("event_id", "must be an event of the pass's series")},
		{"an event of another series", create(pass.ID, inOther.ID, satQuota.ID), field("event_id", "must be an event of the pass's series")},
		{"an event in another currency", create(pass.ID, euro.ID, satQuota.ID),
			field("event_id", "the event is sold in EUR and the pass in TRY: they must match")},
		{"a cancelled event", create(pass.ID, cancelled.ID, satQuota.ID), event.ErrEventCancelled},
		{"an unknown tier", create(pass.ID, sat.ID, uuid.New()), field("tier_id", notThisEvents)},
		{"another event's tier", create(pass.ID, sat.ID, friQuota.ID), field("tier_id", notThisEvents)},
		{"a covered event", create(pass.ID, fri.ID, friQuota.ID), event.ErrPassCoversEvent},
		{"list an unknown pass", func() error { _, err := c.covers.List(t.Context(), uuid.New()); return err }(), event.ErrPassNotFound},
		{"get an event not covered", func() error { _, err := c.covers.Get(t.Context(), pass.ID, sat.ID); return err }(),
			event.ErrPassEventNotFound},
		{"update an event not covered", update(sat.ID, 1, setTier(satQuota.ID)), event.ErrPassEventNotFound},
		{"update an unknown event", update(uuid.New(), 1, setTier(satQuota.ID)), event.ErrPassEventNotFound},
		{"update a stale version", update(fri.ID, 7, setTier(friQuota.ID)), event.ErrVersionMismatch},
		{"an error from change", update(fri.ID, 1, func(*uuid.UUID) error { return boom }), boom},
		{"update to no tier", update(fri.ID, 1, setTier(uuid.Nil())), field("tier_id", "is required")},
		{"update to a tier of another kind", update(fri.ID, 1, setTier(friSeated.ID)),
			field("tier_id", "must be a standing tier, like the pass")},
		{"update to a single tier", update(fri.ID, 1, setTier(friSingle.ID)), event.ErrTierNotSoldViaPasses},
		{"update to another event's tier", update(fri.ID, 1, setTier(satQuota.ID)), field("tier_id", notThisEvents)},
		{"delete an event not covered", c.covers.Delete(t.Context(), pass.ID, sat.ID, 1), event.ErrPassEventNotFound},
		{"delete a stale version", c.covers.Delete(t.Context(), pass.ID, fri.ID, 7), event.ErrVersionMismatch},
	} {
		var invalid *event.ValidationError
		if errors.As(tc.want, &invalid) {
			var got *event.ValidationError
			if !errors.As(tc.got, &got) || !reflect.DeepEqual(got.Fields, invalid.Fields) {
				t.Errorf("%s: got %v, want %v", tc.name, tc.got, invalid.Fields)
			}
		} else if !errors.Is(tc.got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, tc.got, tc.want)
		}
	}
	// The kind and sold_via checks on create, with an event the pass doesn't cover yet.
	satSeated := c.addTier(t, sat, "Seated", event.TierSeated, event.SoldViaPassOnly)
	satSingle := c.addTier(t, sat, "Single", event.TierStanding, event.SoldViaSingle)
	if err := create(pass.ID, sat.ID, satSeated.ID); !reflect.DeepEqual(err, field("tier_id", "must be a standing tier, like the pass")) {
		t.Errorf("a tier of another kind: got %v", err)
	}
	if err := create(pass.ID, sat.ID, satSingle.ID); !errors.Is(err, event.ErrTierNotSoldViaPasses) {
		t.Errorf("a single tier: got %v, want ErrTierNotSoldViaPasses", err)
	}

	// A covered event that is cancelled (M1 step 10; plain SQL here) sells nothing: its tier no longer
	// changes.
	satRow := c.cover(t, pass, sat, satQuota)
	satShared := c.addTier(t, sat, "Shared", event.TierStanding, event.SoldViaShared)
	setStatus(t, c.eventTree, sat.ID, event.EventCancelled)
	if err := update(sat.ID, 1, setTier(satShared.ID)); !errors.Is(err, event.ErrEventCancelled) {
		t.Errorf("change the tier of a cancelled event: got %v, want ErrEventCancelled", err)
	}

	// Once the pass is announced (plain SQL here), its events no longer change.
	if _, err := c.pool.Exec(t.Context(), `UPDATE passes SET status = 'announced', announced_at = now() WHERE id = $1`, pass.ID); err != nil {
		t.Fatalf("announce: %v", err)
	}
	for name, err := range map[string]error{
		"create": create(pass.ID, sat.ID, satQuota.ID),
		"update": update(fri.ID, 1, setTier(friQuota.ID)),
		"delete": c.covers.Delete(t.Context(), pass.ID, fri.ID, 1),
	} {
		if !errors.Is(err, event.ErrPassSetupLocked) {
			t.Errorf("%s with the pass announced: got %v, want ErrPassSetupLocked", name, err)
		}
	}
	checkCovered(t, c, pass.ID, friRow, satRow)
}

// A seated same_seat pass keeps one seat for all its events, so they share one layout; a per_event
// pass picks a seat in each, so its events may be anywhere.
func TestPassEventService_SameSeatEventsShareOneLayout(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	sat := c.addShow(t, c.layout.ID, "Saturday", 13)
	sun := c.addShow(t, c.theatre.ID, "Sunday", 14)
	tiers := map[uuid.UUID]event.Tier{}
	for _, ev := range []event.Event{fri, sat, sun} {
		tiers[ev.ID] = c.addTier(t, ev, "Season", event.TierSeated, event.SoldViaPassOnly)
	}
	seated := func(name string, selection event.PassSeatSelection) event.Pass {
		return c.addPass(t, event.PassInput{Name: name, Kind: event.TierSeated, SeatSelection: new(selection), Currency: "TRY"})
	}

	season := seated("Season ticket", event.SameSeat)
	c.cover(t, season, fri, tiers[fri.ID])
	c.cover(t, season, sat, tiers[sat.ID]) // the same layout
	if _, err := c.covers.Create(t.Context(), season.ID, event.PassEventInput{EventID: sun.ID, TierID: tiers[sun.ID].ID}); !errors.Is(err, event.ErrPassLayoutMismatch) {
		t.Errorf("same_seat, another layout: got %v, want ErrPassLayoutMismatch", err)
	}

	// The first event of a same_seat pass may be in any layout.
	sunday := seated("Sunday only", event.SameSeat)
	c.cover(t, sunday, sun, tiers[sun.ID])

	subscription := seated("Subscription", event.PerEvent)
	for _, ev := range []event.Event{fri, sun} {
		c.cover(t, subscription, ev, tiers[ev.ID])
	}
}

// A tier switched to single while a new row waits for the event's lock: once the event is free the
// tier is read again, so it is refused for what it is now, not for what it was.
func TestPassEventServiceCreate_TierSwitchedToSingleMeanwhile(t *testing.T) {
	c := newCoverTree(t)
	fri := c.addShow(t, c.layout.ID, "Friday", 12)
	quota := c.addTier(t, fri, "Quota", event.TierStanding, event.SoldViaPassOnly)
	pass := c.addPass(t, standingPass("3-day pass"))

	change, err := c.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = change.Rollback(t.Context()) }()
	q := eventdb.New(change)
	if _, err := q.GetEventForUpdate(t.Context(), fri.ID); err != nil { // as TierService.Update does
		t.Fatalf("lock event: %v", err)
	}
	if _, err := q.UpdateTier(t.Context(), eventdb.UpdateTierParams{
		ID: quota.ID, Version: 1, Name: quota.Name, SoldAs: "seat", SoldVia: "single"}); err != nil {
		t.Fatalf("update tier: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := c.covers.Create(t.Context(), pass.ID, event.PassEventInput{EventID: fri.ID, TierID: quota.ID})
		done <- err
	}()
	waitForALockWait(t, c.pool)
	if err := change.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrTierNotSoldViaPasses) {
		t.Errorf("got %v, want ErrTierNotSoldViaPasses", err)
	}
	checkCovered(t, c, pass.ID)
}

// A failing database is reported as itself, never as one of the module's errors.
func TestPassEventService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	pool := newPool(t)
	covers := event.NewPassEventService(pool)
	pool.Close()
	id := uuid.New()
	for name, err := range map[string]error{
		"Get": func() error { _, err := covers.Get(t.Context(), id, id); return err }(),
		"Create": func() error {
			_, err := covers.Create(t.Context(), id, event.PassEventInput{EventID: id, TierID: id})
			return err
		}(),
		"List":   func() error { _, err := covers.List(t.Context(), id); return err }(),
		"Update": func() error { _, err := covers.Update(t.Context(), id, id, 1, setTier(id)); return err }(),
		"Delete": covers.Delete(t.Context(), id, id, 1),
	} {
		if err == nil || errors.Is(err, event.ErrPassEventNotFound) || errors.Is(err, event.ErrPassNotFound) ||
			errors.Is(err, event.ErrVersionMismatch) {
			t.Errorf("%s: got %v, want the database's error", name, err)
		}
	}
}
