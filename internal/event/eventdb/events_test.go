package eventdb_test

import (
	"errors"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// The table's own rules (the CHECKs, the no-overlap rule, the foreign keys keeping a used layout)
// are tested with the migration (migrations_test.go); these tests are about the queries.

// at returns 20:00 UTC on the given day of March 2027, a time well in the future.
func at(day int) time.Time { return time.Date(2027, time.March, day, 20, 0, 0, 0, time.UTC) }

// eventIn returns the parameters of a minimal draft event in the layout, from 20:00 to 23:00 on
// the given day.
func eventIn(layout eventdb.Layout, name string, day int) eventdb.CreateEventParams {
	return eventdb.CreateEventParams{
		LayoutID: layout.ID, HallID: layout.HallID, Name: name,
		StartsAt: at(day), EndsAt: at(day).Add(3 * time.Hour), Currency: "TRY",
	}
}

// createEvent stores an event and returns it.
func createEvent(t *testing.T, q *eventdb.Queries, params eventdb.CreateEventParams) eventdb.Event {
	t.Helper()
	e, err := q.CreateEvent(t.Context(), params)
	if err != nil {
		t.Fatalf("CreateEvent %q: %v", params.Name, err)
	}
	return e
}

// setEventStatus moves an event to a status with plain SQL, setting the times its CHECKs need.
// The lifecycle's queries come in M1 step 10.
func setEventStatus(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, status string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `UPDATE events SET status = $2,
		submitted_at = now(),
		confirmed_at = CASE WHEN $2 IN ('confirmed', 'announced', 'cancelled') THEN now() END,
		announced_at = CASE WHEN $2 IN ('announced', 'cancelled') THEN now() END,
		cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() END
		WHERE id = $1`, id, status)
	if err != nil {
		t.Fatalf("set event %s to %s: %v", id, status, err)
	}
}

// eventNames returns the names of the events, in order.
func eventNames(events []eventdb.Event) []string {
	names := []string{}
	for _, e := range events {
		names = append(names, e.Name)
	}
	return names
}

func TestCreateEvent_StoresEveryColumnAsADraft(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)

	full := eventIn(layout, "Duman", 14)
	full.Description = new("The 2027 tour.")
	full.DoorsOpenAt = new(at(14).Add(-time.Hour))
	full.HallReservedFrom = new(at(14).Add(-4 * time.Hour))
	full.HallReservedUntil = new(at(14).Add(5 * time.Hour))
	full.OnSaleAt = new(at(1))
	full.OffSaleAt = new(at(14).Add(-2 * time.Hour))
	full.PerCustomerLimit = new(int32(6))

	for name, params := range map[string]eventdb.CreateEventParams{
		"all columns":           full,
		"only required columns": eventIn(layout, "Cem Adrian", 15),
	} {
		t.Run(name, func(t *testing.T) {
			created, err := q.CreateEvent(t.Context(), params)
			if err != nil {
				t.Fatalf("CreateEvent: %v", err)
			}
			if created.ID == uuid.Nil() || created.Status != "draft" || created.Version != 1 {
				t.Errorf("id %v, status %q, version %d; want a generated id, draft, 1", created.ID, created.Status, created.Version)
			}
			if created.SubmittedAt != nil || created.ConfirmedAt != nil || created.AnnouncedAt != nil ||
				created.CancelledAt != nil || created.RescheduledAt != nil || created.DeclineReason != nil {
				t.Errorf("lifecycle columns: %+v; want all NULL for a draft", created)
			}

			got, err := q.GetEvent(t.Context(), created.ID)
			if err != nil {
				t.Fatalf("GetEvent: %v", err)
			}
			if got.LayoutID != params.LayoutID || got.HallID != params.HallID || got.SeriesID != nil ||
				got.Name != params.Name || !equalPtr(got.Description, params.Description) ||
				!got.StartsAt.Equal(params.StartsAt) || !got.EndsAt.Equal(params.EndsAt) ||
				!equalTimePtr(got.DoorsOpenAt, params.DoorsOpenAt) ||
				!equalTimePtr(got.HallReservedFrom, params.HallReservedFrom) ||
				!equalTimePtr(got.HallReservedUntil, params.HallReservedUntil) ||
				!equalTimePtr(got.OnSaleAt, params.OnSaleAt) || !equalTimePtr(got.OffSaleAt, params.OffSaleAt) ||
				got.Currency != params.Currency || !equalPtr(got.PerCustomerLimit, params.PerCustomerLimit) {
				t.Errorf("got %+v, want the columns of %+v", got, params)
			}
		})
	}
}

// The event service turns these errors into its own by the constraint's name, so the names are
// checked here, next to the query that breaks them.
func TestCreateEvent_ForeignKeyViolations(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	other := newDraftLayout(t, pool) // in another hall

	unknownLayout := eventIn(layout, "Duman", 14)
	unknownLayout.LayoutID = uuid.New()
	otherHall := eventIn(layout, "Duman", 14)
	otherHall.HallID = other.HallID // the layout isn't in this hall
	unknownSeries := eventIn(layout, "Duman", 14)
	unknownSeries.SeriesID = new(uuid.New())

	tests := []struct {
		name       string
		params     eventdb.CreateEventParams
		constraint string
	}{
		{"unknown layout", unknownLayout, "events_layout_id_fkey"},
		{"a hall that isn't the layout's", otherHall, "events_layout_id_fkey"},
		{"unknown series", unknownSeries, "events_series_id_fkey"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := q.CreateEvent(t.Context(), tt.params)
			if !postgres.IsForeignKeyViolation(err, tt.constraint) {
				t.Errorf("got %v, want a violation of %s", err, tt.constraint)
			}
		})
	}
}

// The service checks the times first, with field errors; these CHECKs are the last line, and
// their names are what an unexpected database error would show.
func TestCreateEvent_BrokenTimeRulesAreCheckViolations(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)

	endsFirst := eventIn(layout, "Duman", 14)
	endsFirst.EndsAt = endsFirst.StartsAt
	saleAfterStart := eventIn(layout, "Duman", 14)
	saleAfterStart.OnSaleAt = new(at(15))
	lowerCaseCurrency := eventIn(layout, "Duman", 14)
	lowerCaseCurrency.Currency = "try"

	for _, tt := range []struct {
		name       string
		params     eventdb.CreateEventParams
		constraint string
	}{
		{"ends when it starts", endsFirst, "events_ends_after_start"},
		{"sales open after the start", saleAfterStart, "events_on_sale_before_start"},
		{"currency not three capital letters", lowerCaseCurrency, "events_currency_check"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := q.CreateEvent(t.Context(), tt.params); !postgres.IsCheckViolation(err, tt.constraint) {
				t.Errorf("got %v, want a violation of %s", err, tt.constraint)
			}
		})
	}
}

// Drafts don't take the hall's time slot: two organizers can draft the same evening.
func TestCreateEvent_DraftsCanShareAnEvening(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	createEvent(t, q, eventIn(layout, "Duman", 14))

	if _, err := q.CreateEvent(t.Context(), eventIn(layout, "Cem Adrian", 14)); err != nil {
		t.Errorf("a second draft on the same evening: %v", err)
	}
}

func TestGetEvent_UnknownIDIsErrNoRows(t *testing.T) {
	q := eventdb.New(newPool(t))

	if _, err := q.GetEvent(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetEvent: got %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.GetEventForUpdate(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetEventForUpdate: got %v, want pgx.ErrNoRows", err)
	}
}

func TestListEvents_OneStatusByStartTimeInPages(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	for _, e := range []struct {
		name string
		day  int
	}{{"third", 20}, {"first", 10}, {"second", 15}, {"fourth", 25}} {
		createEvent(t, q, eventIn(layout, e.name, e.day))
	}
	// Two events starting together are ordered by id.
	tieA := createEvent(t, q, eventIn(layout, "tie a", 30))
	tieB := createEvent(t, q, eventIn(layout, "tie b", 30))
	wantTie := []string{"tie a", "tie b"}
	if tieA.ID.Compare(tieB.ID) > 0 {
		wantTie = []string{"tie b", "tie a"}
	}
	submitted := createEvent(t, q, eventIn(layout, "submitted", 12))
	setEventStatus(t, pool, submitted.ID, "submitted")

	// Pages of 2, each continuing after the last event of the one before.
	var got []string
	after := eventdb.ListEventsParams{Status: "draft", PageSize: 2}
	for page := 1; ; page++ {
		events, err := q.ListEvents(t.Context(), after)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		got = append(got, eventNames(events)...)
		if len(events) < 2 {
			break
		}
		last := events[len(events)-1]
		after.AfterStartsAt, after.AfterID = last.StartsAt, last.ID
	}
	want := append([]string{"first", "second", "third", "fourth"}, wantTie...)
	if !equalNames(got, want) {
		t.Errorf("drafts: got %q, want %q", got, want)
	}

	others, err := q.ListEvents(t.Context(), eventdb.ListEventsParams{Status: "submitted", PageSize: 10})
	if err != nil || !equalNames(eventNames(others), []string{"submitted"}) {
		t.Errorf("submitted: got %q, %v; want [submitted]", eventNames(others), err)
	}
}

func TestUpdateEvent_ReplacesColumnsOfADraftAndBumpsVersion(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	elsewhere := newDraftLayout(t, pool) // another hall's layout: a draft can move anywhere
	created := createEvent(t, q, eventIn(layout, "Duman", 14))

	params := eventdb.UpdateEventParams{
		ID: created.ID, Version: created.Version,
		LayoutID: elsewhere.ID, HallID: elsewhere.HallID,
		Name: "Duman – extra show", Description: new("Added by demand."),
		StartsAt: at(16), EndsAt: at(16).Add(2 * time.Hour), OnSaleAt: new(at(2)),
		Currency: "EUR", PerCustomerLimit: new(int32(4)),
	}
	updated, err := q.UpdateEvent(t.Context(), params)
	if err != nil {
		t.Fatalf("UpdateEvent: %v", err)
	}
	if updated.LayoutID != elsewhere.ID || updated.HallID != elsewhere.HallID || updated.Name != params.Name ||
		!updated.StartsAt.Equal(at(16)) || updated.Currency != "EUR" || *updated.PerCustomerLimit != 4 ||
		updated.Status != "draft" || updated.Version != created.Version+1 || !updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("got %+v; want the new values, still a draft, version %d, a later updated_at", updated, created.Version+1)
	}

	// A mismatched hall breaks the same foreign key as on create.
	params.Version, params.HallID = updated.Version, layout.HallID
	if _, err := q.UpdateEvent(t.Context(), params); !postgres.IsForeignKeyViolation(err, "events_layout_id_fkey") {
		t.Errorf("a hall that isn't the layout's: got %v, want a violation of events_layout_id_fkey", err)
	}
}

// UpdateEvent changes nothing unless the id and the version match and the event is a draft; the
// service reads the event first (locked) to tell the cases apart.
func TestUpdateEvent_NoMatchIsErrNoRows(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	draft := createEvent(t, q, eventIn(layout, "Duman", 14))
	submitted := createEvent(t, q, eventIn(layout, "Cem Adrian", 20))
	setEventStatus(t, pool, submitted.ID, "submitted")

	update := func(id uuid.UUID, version int32) error {
		_, err := q.UpdateEvent(t.Context(), eventdb.UpdateEventParams{
			ID: id, Version: version, LayoutID: layout.ID, HallID: layout.HallID, Name: "X",
			StartsAt: at(22), EndsAt: at(22).Add(time.Hour), Currency: "TRY",
		})
		return err
	}
	for name, err := range map[string]error{
		"unknown id":           update(uuid.New(), 1),
		"other version":        update(draft.ID, draft.Version+1),
		"not a draft any more": update(submitted.ID, submitted.Version),
	} {
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s: got %v, want pgx.ErrNoRows", name, err)
		}
	}
}

// An event can be deleted until it is announced: nothing is sold before that.
func TestDeleteEvent_OnlyBeforeAnnouncing(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)

	for day, status := range map[int]string{10: "draft", 11: "submitted", 12: "confirmed", 13: "announced", 14: "cancelled"} {
		t.Run(status, func(t *testing.T) {
			e := createEvent(t, q, eventIn(layout, status, day))
			if status != "draft" {
				setEventStatus(t, pool, e.ID, status)
			}
			if deleted, err := q.DeleteEvent(t.Context(), eventdb.DeleteEventParams{ID: e.ID, Version: e.Version + 1}); err != nil || deleted != 0 {
				t.Errorf("other version: deleted %d, %v; want 0", deleted, err)
			}
			want := int64(1)
			if status == "announced" || status == "cancelled" {
				want = 0 // kept for history; it may have sold tickets
			}
			deleted, err := q.DeleteEvent(t.Context(), eventdb.DeleteEventParams{ID: e.ID, Version: e.Version})
			if err != nil || deleted != want {
				t.Errorf("current version: deleted %d, %v; want %d", deleted, err, want)
			}
		})
	}
}

// equalTimePtr reports whether two optional times are both nil or the same instant.
func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// eventAt returns the parameters of a minimal event in the layout from start to end.
func eventAt(layout eventdb.Layout, name string, start, end time.Time) eventdb.CreateEventParams {
	return eventdb.CreateEventParams{
		LayoutID: layout.ID, HallID: layout.HallID, Name: name, StartsAt: start, EndsAt: end, Currency: "TRY",
	}
}

// The questions the venue tree asks about its events. "Upcoming" is submitted, confirmed or
// announced, and not over yet (the hall reservation's end when there is one); drafts never count.
func TestTreeEventQueries(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	now := time.Now()
	layout := newDraftLayout(t, pool)
	hall, err := q.GetHall(t.Context(), layout.HallID)
	if err != nil {
		t.Fatalf("GetHall: %v", err)
	}
	ask := func() map[string]bool {
		t.Helper()
		answers := map[string]bool{}
		for name, f := range map[string]func() (bool, error){
			"layout past draft":    func() (bool, error) { return q.LayoutHasEventsPastDraft(t.Context(), layout.ID) },
			"layout upcoming":      func() (bool, error) { return q.LayoutHasUpcomingEvents(t.Context(), layout.ID) },
			"hall upcoming":        func() (bool, error) { return q.HallHasUpcomingEvents(t.Context(), hall.ID) },
			"venue upcoming":       func() (bool, error) { return q.VenueHasUpcomingEvents(t.Context(), hall.VenueID) },
			"venue ever confirmed": func() (bool, error) { return q.VenueHasConfirmedEvents(t.Context(), hall.VenueID) },
		} {
			answer, err := f()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			answers[name] = answer
		}
		return answers
	}
	check := func(step string, want map[string]bool) {
		t.Helper()
		if got := ask(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\ngot  %v\nwant %v", step, got, want)
		}
	}
	answers := func(pastDraft, upcoming, confirmed bool) map[string]bool {
		return map[string]bool{"layout past draft": pastDraft, "layout upcoming": upcoming,
			"hall upcoming": upcoming, "venue upcoming": upcoming, "venue ever confirmed": confirmed}
	}

	// Another venue's events never count.
	elsewhere := newDraftLayout(t, pool)
	setEventStatus(t, pool, createEvent(t, q, eventAt(elsewhere, "elsewhere", now.Add(24*time.Hour), now.Add(27*time.Hour))).ID, "announced")
	check("nothing yet", answers(false, false, false))

	createEvent(t, q, eventAt(layout, "draft", now.Add(24*time.Hour), now.Add(27*time.Hour)))
	check("a draft", answers(false, false, false))

	past := createEvent(t, q, eventAt(layout, "past", now.Add(-72*time.Hour), now.Add(-69*time.Hour)))
	setEventStatus(t, pool, past.ID, "announced")
	check("an announced event that is over", answers(true, false, true))

	// Over as a show, but the hall is still being cleared: still upcoming.
	clearing := eventAt(layout, "clearing", now.Add(-3*time.Hour), now.Add(-time.Hour))
	clearing.HallReservedUntil = new(now.Add(time.Hour))
	clearingEvent := createEvent(t, q, clearing)
	setEventStatus(t, pool, clearingEvent.ID, "confirmed")
	check("a confirmed event whose hall is still reserved", answers(true, true, true))
	if _, err := q.DeleteEvent(t.Context(), eventdb.DeleteEventParams{ID: clearingEvent.ID, Version: clearingEvent.Version}); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	cancelled := createEvent(t, q, eventAt(layout, "cancelled", now.Add(48*time.Hour), now.Add(51*time.Hour)))
	setEventStatus(t, pool, cancelled.ID, "cancelled")
	check("a cancelled future event", answers(true, false, true))

	submitted := createEvent(t, q, eventAt(layout, "submitted", now.Add(96*time.Hour), now.Add(99*time.Hour)))
	setEventStatus(t, pool, submitted.ID, "submitted")
	check("a submitted future event", answers(true, true, true))
}

// A submitted event alone doesn't lock the venue's place: the venue hasn't agreed yet.
func TestVenueHasConfirmedEvents_NotForSubmittedOnes(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	hall, err := q.GetHall(t.Context(), layout.HallID)
	if err != nil {
		t.Fatalf("GetHall: %v", err)
	}
	setEventStatus(t, pool, createEvent(t, q, eventIn(layout, "submitted", 14)).ID, "submitted")

	if confirmed, err := q.VenueHasConfirmedEvents(t.Context(), hall.VenueID); err != nil || confirmed {
		t.Errorf("got %v, %v; want false", confirmed, err)
	}
}
