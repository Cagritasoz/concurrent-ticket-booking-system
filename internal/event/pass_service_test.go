package event_test

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// passTree is a series and the services to work on its passes. Passes need nothing of the venue
// tree.
type passTree struct {
	pool   *pgxpool.Pool
	passes *event.PassService
	prices *event.PassPriceService
	series event.Series
	setSQL func(t *testing.T, sql string, args ...any) // runs plain SQL on the tree's database
}

func newPassTree(t *testing.T) passTree {
	t.Helper()
	pool := newPool(t)
	return passTree{
		pool:   pool,
		passes: event.NewPassService(pool),
		prices: event.NewPassPriceService(pool),
		series: addSeries(t, event.NewSeriesService(pool), "Festival 2027"),
		setSQL: func(t *testing.T, sql string, args ...any) {
			t.Helper()
			if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		},
	}
}

// standingPass is a valid standing pass's input.
func standingPass(name string) event.PassInput {
	return event.PassInput{Name: name, Kind: event.TierStanding, Currency: "TRY"}
}

func (pt passTree) addPass(t *testing.T, in event.PassInput) event.Pass {
	t.Helper()
	p, err := pt.passes.Create(t.Context(), pt.series.ID, in)
	if err != nil {
		t.Fatalf("Create pass %q: %v", in.Name, err)
	}
	return p
}

func TestPassService_CreateGetListUpdateAndDelete(t *testing.T) {
	pt := newPassTree(t)
	onSale := time.Date(2027, time.March, 1, 10, 0, 0, 123456789, time.FixedZone("TRT", 3*60*60))

	season := pt.addPass(t, event.PassInput{Name: " Season ticket ", Description: new(" Every home match. "),
		Kind: event.TierSeated, SeatSelection: new(event.SameSeat), Currency: "TRY",
		PerCustomerLimit: new(4), OnSaleAt: &onSale})
	want := event.Pass{ID: season.ID, SeriesID: pt.series.ID, Name: "Season ticket", Description: new("Every home match."),
		Kind: event.TierSeated, SeatSelection: new(event.SameSeat), Currency: "TRY", PerCustomerLimit: new(4),
		OnSaleAt: new(time.Date(2027, time.March, 1, 7, 0, 0, 123456000, time.UTC)), // UTC, to the microsecond
		Status:   event.PassDraft, Version: 1, CreatedAt: season.CreatedAt, UpdatedAt: season.CreatedAt}
	if !reflect.DeepEqual(season, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", season, want)
	}
	if got, err := pt.passes.Get(t.Context(), season.ID); err != nil || !reflect.DeepEqual(got, season) {
		t.Errorf("Get: got %+v, %v; want what Create returned", got, err)
	}

	// Listed by name, ignoring case.
	threeDay := pt.addPass(t, standingPass("3-day pass"))
	vip := pt.addPass(t, standingPass("a VIP pass"))
	list, err := pt.passes.List(t.Context(), pt.series.ID)
	if err != nil || len(list) != 3 || list[0].ID != threeDay.ID || list[1].ID != vip.ID || list[2].ID != season.ID {
		t.Errorf("List: got %+v, %v; want 3-day pass, a VIP pass, Season ticket", list, err)
	}

	updated, err := pt.passes.Update(t.Context(), season.ID, 1, func(in *event.PassInput) error {
		in.Name, in.Description, in.Currency, in.PerCustomerLimit, in.OnSaleAt = "Season 27/28", nil, "EUR", nil, nil
		return nil
	})
	if err != nil || updated.Version != 2 || updated.Name != "Season 27/28" || updated.Description != nil ||
		updated.Currency != "EUR" || updated.PerCustomerLimit != nil || updated.OnSaleAt != nil ||
		updated.Kind != event.TierSeated || *updated.SeatSelection != event.SameSeat {
		t.Errorf("Update: got %+v, %v", updated, err)
	}

	if err := pt.passes.Delete(t.Context(), season.ID, 2); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := pt.passes.Get(t.Context(), season.ID); !errors.Is(err, event.ErrPassNotFound) {
		t.Errorf("Get after Delete: got %v, want ErrPassNotFound", err)
	}
}

func TestPassService_InvalidInputStoresNothing(t *testing.T) {
	pt := newPassTree(t)
	stored := pt.addPass(t, standingPass("3-day pass"))
	check := func(what string, err error, want ...event.FieldError) {
		t.Helper()
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
			t.Errorf("%s: got %v, want %v", what, err, want)
		}
	}
	create := func(in event.PassInput) error {
		_, err := pt.passes.Create(t.Context(), pt.series.ID, in)
		return err
	}
	const currency = "must be a three-letter ISO 4217 code in capital letters, e.g. TRY"

	check("nothing set", create(event.PassInput{}),
		event.FieldError{Field: "name", Message: "is required"},
		event.FieldError{Field: "kind", Message: "must be seated or standing"},
		event.FieldError{Field: "currency", Message: currency})
	check("too long, a bad currency and limit", create(event.PassInput{Name: strings.Repeat("x", 101),
		Description: new(strings.Repeat("x", 2001)), Kind: event.TierStanding, Currency: "try", PerCustomerLimit: new(0)}),
		event.FieldError{Field: "name", Message: "must be at most 100 characters"},
		event.FieldError{Field: "description", Message: "must be at most 2000 characters"},
		event.FieldError{Field: "currency", Message: currency},
		event.FieldError{Field: "per_customer_limit", Message: "must be between 1 and 2147483647"})
	check("a seated pass without seat_selection", create(event.PassInput{Name: "S", Kind: event.TierSeated, Currency: "TRY"}),
		event.FieldError{Field: "seat_selection", Message: "is required for a seated pass: same_seat or per_event"})
	check("an unknown seat_selection", create(event.PassInput{Name: "S", Kind: event.TierSeated,
		SeatSelection: new(event.PassSeatSelection("any")), Currency: "TRY"}),
		event.FieldError{Field: "seat_selection", Message: "must be same_seat or per_event"})
	check("a standing pass with seat_selection", create(event.PassInput{Name: "S", Kind: event.TierStanding,
		SeatSelection: new(event.PerEvent), Currency: "TRY"}),
		event.FieldError{Field: "seat_selection", Message: "must be left out for a standing pass: it has no seats"})

	_, err := pt.passes.Update(t.Context(), stored.ID, 1, func(in *event.PassInput) error {
		in.Name, in.Kind, in.SeatSelection = "", event.TierSeated, new(event.SameSeat)
		return nil
	})
	check("update the kind and seat_selection", err,
		event.FieldError{Field: "name", Message: "is required"},
		event.FieldError{Field: "kind", Message: "can't be changed: delete the pass and create another"},
		event.FieldError{Field: "seat_selection", Message: "can't be changed: delete the pass and create another"})

	if list, err := pt.passes.List(t.Context(), pt.series.ID); err != nil || len(list) != 1 || !reflect.DeepEqual(list[0], stored) {
		t.Errorf("stored passes: got %+v, %v; want only the first, unchanged", list, err)
	}
}

func TestPassService_Refusals(t *testing.T) {
	pt := newPassTree(t)
	threeDay := pt.addPass(t, standingPass("3-day pass"))
	vip := pt.addPass(t, standingPass("VIP pass"))
	rename := func(name string) func(*event.PassInput) error {
		return func(in *event.PassInput) error { in.Name = name; return nil }
	}
	update := func(id uuid.UUID, version int, change func(*event.PassInput) error) error {
		_, err := pt.passes.Update(t.Context(), id, version, change)
		return err
	}
	create := func(seriesID uuid.UUID, name string) error {
		_, err := pt.passes.Create(t.Context(), seriesID, standingPass(name))
		return err
	}
	list := func(seriesID uuid.UUID) error { _, err := pt.passes.List(t.Context(), seriesID); return err }
	get := func(id uuid.UUID) error { _, err := pt.passes.Get(t.Context(), id); return err }
	boom := errors.New("boom")

	for _, c := range []struct {
		name      string
		got, want error
	}{
		{"create in an unknown series", create(uuid.New(), "X"), event.ErrSeriesNotFound},
		{"list an unknown series", list(uuid.New()), event.ErrSeriesNotFound},
		{"create onto a taken name", create(pt.series.ID, "3-DAY PASS"), event.ErrPassNameTaken},
		{"rename onto a taken name", update(vip.ID, 1, rename("3-day Pass")), event.ErrPassNameTaken},
		{"get an unknown pass", get(uuid.New()), event.ErrPassNotFound},
		{"update an unknown pass", update(uuid.New(), 1, rename("X")), event.ErrPassNotFound},
		{"update a stale version", update(threeDay.ID, 7, rename("X")), event.ErrVersionMismatch},
		{"an error from change", update(threeDay.ID, 1, func(*event.PassInput) error { return boom }), boom},
		{"delete an unknown pass", pt.passes.Delete(t.Context(), uuid.New(), 1), event.ErrPassNotFound},
		{"delete a stale version", pt.passes.Delete(t.Context(), threeDay.ID, 7), event.ErrVersionMismatch},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}

	// An announced pass, and a cancelled one, change through the lifecycle (M1 step 10; plain SQL
	// here) and stay for history.
	pt.setSQL(t, `UPDATE passes SET status = 'announced', announced_at = now() WHERE id = $1`, threeDay.ID)
	pt.setSQL(t, `UPDATE passes SET status = 'cancelled', announced_at = now(), cancelled_at = now() WHERE id = $1`, vip.ID)
	for _, p := range []event.Pass{threeDay, vip} {
		if err := update(p.ID, 1, rename("X")); !errors.Is(err, event.ErrPassNotDraft) {
			t.Errorf("update %s: got %v, want ErrPassNotDraft", p.Name, err)
		}
		if err := pt.passes.Delete(t.Context(), p.ID, 1); !errors.Is(err, event.ErrPassAnnounced) {
			t.Errorf("delete %s: got %v, want ErrPassAnnounced", p.Name, err)
		}
	}
	// The version comes first: a stale caller reads the pass again before learning its status.
	if err := update(threeDay.ID, 7, rename("X")); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("stale update of an announced pass: got %v, want ErrVersionMismatch", err)
	}
}

// Ten admins create a pass of one name at once: the unique index lets exactly one win.
func TestPassServiceCreate_ConcurrentCreatesOfOneNameHaveOneWinner(t *testing.T) {
	pt := newPassTree(t)
	errs := make([]error, 10)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = pt.passes.Create(t.Context(), pt.series.ID, standingPass("3-day pass")) })
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case !errors.Is(err, event.ErrPassNameTaken):
			t.Errorf("got %v, want nil or ErrPassNameTaken", err)
		}
	}
	if wins != 1 {
		t.Errorf("got %d winners, want 1", wins)
	}
}

// A failing database is reported as itself, never as one of the module's errors.
func TestPassService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	pool := newPool(t)
	passes := event.NewPassService(pool)
	pool.Close()
	id := uuid.New()
	for name, err := range map[string]error{
		"Get":    func() error { _, err := passes.Get(t.Context(), id); return err }(),
		"Create": func() error { _, err := passes.Create(t.Context(), id, standingPass("X")); return err }(),
		"List":   func() error { _, err := passes.List(t.Context(), id); return err }(),
		"Update": func() error {
			_, err := passes.Update(t.Context(), id, 1, func(*event.PassInput) error { return nil })
			return err
		}(),
		"Delete": passes.Delete(t.Context(), id, 1),
	} {
		if err == nil || errors.Is(err, event.ErrPassNotFound) || errors.Is(err, event.ErrSeriesNotFound) ||
			errors.Is(err, event.ErrVersionMismatch) {
			t.Errorf("%s: got %v, want the database's error", name, err)
		}
	}
}
