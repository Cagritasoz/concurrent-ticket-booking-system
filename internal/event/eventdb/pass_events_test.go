package eventdb_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

func TestPassEvents_CreateGetListUpdateAndDelete(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	series := createSeries(t, q, "Festival 2027")
	hallID := newHall(t, pool)
	concert, theatre := newLayout(t, q, hallID, "Concert"), newLayout(t, q, hallID, "Theatre")
	inSeries := func(layout eventdb.Layout, name string, day int) eventdb.Event {
		params := eventIn(layout, name, day)
		params.SeriesID = &series.ID
		return createEvent(t, q, params)
	}
	sat, fri, sun := inSeries(concert, "Saturday", 13), inSeries(concert, "Friday", 12), inSeries(theatre, "Sunday", 14)
	quota := func(ev eventdb.Event, soldVia string) eventdb.TicketTier {
		params := tierIn(ev.ID, "3-day pass "+soldVia)
		params.SoldVia = soldVia
		return createTier(t, q, params)
	}
	satQuota, satShared, friQuota, sunQuota := quota(sat, "pass_only"), quota(sat, "shared"), quota(fri, "pass_only"), quota(sun, "pass_only")
	pass, err := q.CreatePass(t.Context(), standingPass(series.ID, "3-day pass"))
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	cover := func(ev eventdb.Event, tier eventdb.TicketTier) eventdb.PassEvent {
		t.Helper()
		row, err := q.CreatePassEvent(t.Context(), eventdb.CreatePassEventParams{PassID: pass.ID, EventID: ev.ID,
			TierID: tier.ID, SeriesID: series.ID, Currency: "TRY", Kind: "standing", TierSoldVia: tier.SoldVia})
		if err != nil {
			t.Fatalf("CreatePassEvent %s: %v", ev.Name, err)
		}
		return row
	}

	satRow := cover(sat, satQuota)
	if satRow.Version != 1 || satRow.TierID != satQuota.ID || !satRow.UpdatedAt.Equal(satRow.CreatedAt) {
		t.Errorf("created: got %+v, want version 1", satRow)
	}
	cover(fri, friQuota)
	cover(sun, sunQuota)
	if got, err := q.GetPassEvent(t.Context(), eventdb.GetPassEventParams{PassID: pass.ID, EventID: sat.ID}); err != nil || got.TierID != satQuota.ID {
		t.Errorf("GetPassEvent: got %+v, %v", got, err)
	}

	// Listed by the events' start time, though Saturday was added first.
	list, err := q.ListPassEvents(t.Context(), pass.ID)
	if err != nil || len(list) != 3 || list[0].EventID != fri.ID || list[1].EventID != sat.ID || list[2].EventID != sun.ID {
		t.Errorf("ListPassEvents: got %+v, %v; want Friday, Saturday, Sunday", list, err)
	}
	// The layouts of the other events, each once.
	layouts, err := q.ListPassLayouts(t.Context(), eventdb.ListPassLayoutsParams{PassID: pass.ID, ExceptEventID: sun.ID})
	if err != nil || len(layouts) != 1 || layouts[0] != concert.ID {
		t.Errorf("ListPassLayouts without Sunday: got %v, %v; want only Concert", layouts, err)
	}
	layouts, err = q.ListPassLayouts(t.Context(), eventdb.ListPassLayoutsParams{PassID: pass.ID, ExceptEventID: uuid.New()})
	if err != nil || len(layouts) != 2 {
		t.Errorf("ListPassLayouts of every event: got %v, %v; want Concert and Theatre", layouts, err)
	}

	updated, err := q.UpdatePassEventTier(t.Context(), eventdb.UpdatePassEventTierParams{PassID: pass.ID, EventID: sat.ID,
		Version: 1, TierID: satShared.ID, TierSoldVia: "shared"})
	if err != nil || updated.Version != 2 || updated.TierID != satShared.ID || updated.TierSoldVia != "shared" {
		t.Errorf("UpdatePassEventTier: got %+v, %v", updated, err)
	}
	if _, err := q.UpdatePassEventTier(t.Context(), eventdb.UpdatePassEventTierParams{PassID: pass.ID, EventID: sat.ID,
		Version: 1, TierID: satQuota.ID, TierSoldVia: "pass_only"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("UpdatePassEventTier at an old version: got %v, want pgx.ErrNoRows", err)
	}

	if n, err := q.DeletePassEvent(t.Context(), eventdb.DeletePassEventParams{PassID: pass.ID, EventID: sat.ID, Version: 1}); n != 0 || err != nil {
		t.Errorf("DeletePassEvent at an old version: got %d, %v; want 0", n, err)
	}
	if n, err := q.DeletePassEvent(t.Context(), eventdb.DeletePassEventParams{PassID: pass.ID, EventID: sat.ID, Version: 2}); n != 1 || err != nil {
		t.Errorf("DeletePassEvent: got %d, %v; want 1", n, err)
	}
	if _, err := q.GetPassEvent(t.Context(), eventdb.GetPassEventParams{PassID: pass.ID, EventID: sat.ID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetPassEvent after delete: got %v, want pgx.ErrNoRows", err)
	}
}

func TestGetEventForShare(t *testing.T) {
	pool := newPool(t)
	ev := newDraftEvent(t, pool)
	q := eventdb.New(pool)
	if got, err := q.GetEventForShare(t.Context(), ev.ID); err != nil || got.ID != ev.ID {
		t.Errorf("got %+v, %v; want the event", got, err)
	}
	if _, err := q.GetEventForShare(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("unknown id: got %v, want pgx.ErrNoRows", err)
	}
}

func TestEventInSameSeatPass(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	series := createSeries(t, q, "Season 2027")
	layout := newLayout(t, q, newHall(t, pool), "Stadium")
	params := eventIn(layout, "Match 1", 12)
	params.SeriesID = &series.ID
	match := createEvent(t, q, params)
	tierParams := seatedTier(match.ID, "Season")
	tierParams.SoldVia = "pass_only"
	tier := createTier(t, q, tierParams)
	check := func(when string, want bool) {
		t.Helper()
		if got, err := q.EventInSameSeatPass(t.Context(), match.ID); err != nil || got != want {
			t.Errorf("%s: got %v, %v; want %v", when, got, err, want)
		}
	}
	cover := func(selection string) {
		t.Helper()
		pass, err := q.CreatePass(t.Context(), eventdb.CreatePassParams{SeriesID: series.ID, Name: selection,
			Kind: "seated", SeatSelection: &selection, Currency: "TRY"})
		if err != nil {
			t.Fatalf("CreatePass: %v", err)
		}
		if _, err := q.CreatePassEvent(t.Context(), eventdb.CreatePassEventParams{PassID: pass.ID, EventID: match.ID,
			TierID: tier.ID, SeriesID: series.ID, Currency: "TRY", Kind: "seated", TierSoldVia: "pass_only"}); err != nil {
			t.Fatalf("CreatePassEvent: %v", err)
		}
	}

	check("no pass", false)
	cover("per_event")
	check("a per_event pass", false)
	cover("same_seat")
	check("a same_seat pass", true)
}
