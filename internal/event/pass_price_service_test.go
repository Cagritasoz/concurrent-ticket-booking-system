package event_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// adultPrice is a valid price option's input.
func adultPrice(amount int64) event.PassPriceInput {
	return event.PassPriceInput{Name: "Adult", Amount: new(amount), Visibility: event.VisibilityPublic}
}

func (pt passTree) addPrice(t *testing.T, passID uuid.UUID, in event.PassPriceInput) event.PassPrice {
	t.Helper()
	p, err := pt.prices.Create(t.Context(), passID, in)
	if err != nil {
		t.Fatalf("Create price %q: %v", in.Name, err)
	}
	return p
}

// checkPassPrices fails the test unless the pass's options are exactly want, in order.
func checkPassPrices(t *testing.T, pt passTree, passID uuid.UUID, want ...event.PassPrice) {
	t.Helper()
	got, err := pt.prices.List(t.Context(), passID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 || len(want) != 0 {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("stored options:\n got %+v\nwant %+v", got, want)
		}
	}
}

func TestPassPriceService_CreateGetListUpdateAndDelete(t *testing.T) {
	pt := newPassTree(t)
	pass := pt.addPass(t, standingPass("3-day pass"))
	checkPassPrices(t, pt, pass.ID)

	adult := pt.addPrice(t, pass.ID, event.PassPriceInput{Name: " Adult ", Description: new(" Over 18. "),
		Amount: new(int64(130000)), Visibility: event.VisibilityPublic})
	want := event.PassPrice{ID: adult.ID, PassID: pass.ID, Name: "Adult", Description: new("Over 18."), Amount: 130000,
		Visibility: event.VisibilityPublic, Version: 1, CreatedAt: adult.CreatedAt, UpdatedAt: adult.CreatedAt}
	if !reflect.DeepEqual(adult, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", adult, want)
	}
	if got, err := pt.prices.Get(t.Context(), adult.ID); err != nil || !reflect.DeepEqual(got, adult) {
		t.Errorf("Get: got %+v, %v; want what Create returned", got, err)
	}

	// Free and admin-only: a staff pass. Listed in creation order, so after Adult, though its name
	// sorts first.
	invite := pt.addPrice(t, pass.ID, event.PassPriceInput{Name: "Access (staff)", Amount: new(int64(0)),
		Visibility: event.VisibilityAdmin})
	// Another pass's options aren't listed, and may share a name.
	other := pt.addPass(t, standingPass("VIP pass"))
	pt.addPrice(t, other.ID, adultPrice(250000))
	checkPassPrices(t, pt, pass.ID, adult, invite)

	updated, err := pt.prices.Update(t.Context(), adult.ID, 1, func(in *event.PassPriceInput) error {
		in.Name, in.Description, in.Amount, in.Visibility = "Adult (early)", nil, new(int64(110000)), event.VisibilityAdmin
		return nil
	})
	if err != nil || updated.Version != 2 || updated.Name != "Adult (early)" || updated.Description != nil ||
		updated.Amount != 110000 || updated.Visibility != event.VisibilityAdmin {
		t.Errorf("Update: got %+v, %v", updated, err)
	}

	if err := pt.prices.Delete(t.Context(), adult.ID, 2); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := pt.prices.Get(t.Context(), adult.ID); !errors.Is(err, event.ErrPassPriceNotFound) {
		t.Errorf("Get after Delete: got %v, want ErrPassPriceNotFound", err)
	}
	checkPassPrices(t, pt, pass.ID, invite)

	// Deleting the pass deletes its options.
	if err := pt.passes.Delete(t.Context(), pass.ID, 1); err != nil {
		t.Fatalf("Delete pass: %v", err)
	}
	if _, err := pt.prices.Get(t.Context(), invite.ID); !errors.Is(err, event.ErrPassPriceNotFound) {
		t.Errorf("option of a deleted pass: got %v, want ErrPassPriceNotFound", err)
	}
}

func TestPassPriceService_InvalidInputStoresNothing(t *testing.T) {
	pt := newPassTree(t)
	pass := pt.addPass(t, standingPass("3-day pass"))
	stored := pt.addPrice(t, pass.ID, adultPrice(130000))
	check := func(what string, err error, want ...event.FieldError) {
		t.Helper()
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
			t.Errorf("%s: got %v, want %v", what, err, want)
		}
	}
	create := func(in event.PassPriceInput) error {
		_, err := pt.prices.Create(t.Context(), pass.ID, in)
		return err
	}
	const visibility = "must be public or admin"
	const amountRange = "must be between 0 and 99999999"

	check("nothing set", create(event.PassPriceInput{}),
		event.FieldError{Field: "name", Message: "is required"},
		event.FieldError{Field: "amount", Message: "is required"},
		event.FieldError{Field: "visibility", Message: visibility})
	check("too long, a negative amount", create(event.PassPriceInput{Name: strings.Repeat("x", 101),
		Description: new(strings.Repeat("x", 2001)), Amount: new(int64(-1)), Visibility: event.VisibilityPublic}),
		event.FieldError{Field: "name", Message: "must be at most 100 characters"},
		event.FieldError{Field: "description", Message: "must be at most 2000 characters"},
		event.FieldError{Field: "amount", Message: amountRange})
	check("over Stripe's limit", create(event.PassPriceInput{Name: "S", Amount: new(int64(event.MaxPriceAmount + 1)),
		Visibility: "everyone"}),
		event.FieldError{Field: "amount", Message: amountRange},
		event.FieldError{Field: "visibility", Message: visibility})

	_, err := pt.prices.Update(t.Context(), stored.ID, 1, func(in *event.PassPriceInput) error {
		in.Name, in.Amount = "", nil
		return nil
	})
	check("update to no name and no amount", err,
		event.FieldError{Field: "name", Message: "is required"},
		event.FieldError{Field: "amount", Message: "is required"})

	checkPassPrices(t, pt, pass.ID, stored)
}

func TestPassPriceService_Refusals(t *testing.T) {
	pt := newPassTree(t)
	pass := pt.addPass(t, standingPass("3-day pass"))
	adult := pt.addPrice(t, pass.ID, adultPrice(130000))
	student := pt.addPrice(t, pass.ID, event.PassPriceInput{Name: "Student", Amount: new(int64(90000)),
		Visibility: event.VisibilityPublic})
	rename := func(name string) func(*event.PassPriceInput) error {
		return func(in *event.PassPriceInput) error { in.Name = name; return nil }
	}
	update := func(id uuid.UUID, version int, change func(*event.PassPriceInput) error) error {
		_, err := pt.prices.Update(t.Context(), id, version, change)
		return err
	}
	create := func(passID uuid.UUID, name string) error {
		_, err := pt.prices.Create(t.Context(), passID, event.PassPriceInput{Name: name, Amount: new(int64(1)),
			Visibility: event.VisibilityPublic})
		return err
	}
	list := func(passID uuid.UUID) error { _, err := pt.prices.List(t.Context(), passID); return err }
	get := func(id uuid.UUID) error { _, err := pt.prices.Get(t.Context(), id); return err }
	boom := errors.New("boom")

	for _, c := range []struct {
		name      string
		got, want error
	}{
		{"create in an unknown pass", create(uuid.New(), "X"), event.ErrPassNotFound},
		{"list an unknown pass", list(uuid.New()), event.ErrPassNotFound},
		{"create onto a taken name", create(pass.ID, "ADULT"), event.ErrPassPriceNameTaken},
		{"rename onto a taken name", update(student.ID, 1, rename("adult")), event.ErrPassPriceNameTaken},
		{"get an unknown option", get(uuid.New()), event.ErrPassPriceNotFound},
		{"update an unknown option", update(uuid.New(), 1, rename("X")), event.ErrPassPriceNotFound},
		{"update a stale version", update(adult.ID, 7, rename("X")), event.ErrVersionMismatch},
		{"an error from change", update(adult.ID, 1, func(*event.PassPriceInput) error { return boom }), boom},
		{"delete an unknown option", pt.prices.Delete(t.Context(), uuid.New(), 1), event.ErrPassPriceNotFound},
		{"delete a stale version", pt.prices.Delete(t.Context(), adult.ID, 7), event.ErrVersionMismatch},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}

	// Once the pass is announced (M1 step 10; plain SQL here), or was before being cancelled, what
	// it sells no longer changes. Reading still works.
	for _, status := range []string{"announced", "cancelled"} {
		pt.setSQL(t, `UPDATE passes SET status = $2, announced_at = now(),
			cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() END WHERE id = $1`, pass.ID, status)
		for name, err := range map[string]error{
			"create": create(pass.ID, "Child"),
			"update": update(adult.ID, 1, rename("X")),
			"delete": pt.prices.Delete(t.Context(), adult.ID, 1),
		} {
			if !errors.Is(err, event.ErrPassSetupLocked) {
				t.Errorf("%s with the pass %s: got %v, want ErrPassSetupLocked", name, status, err)
			}
		}
	}
	checkPassPrices(t, pt, pass.ID, adult, student)
}

// A pass announced while a new option waits for the pass's lock: the option sees the pass
// announced, so an announced pass never gains an option.
func TestPassPriceServiceCreate_PassAnnouncedMeanwhile(t *testing.T) {
	pt := newPassTree(t)
	pass := pt.addPass(t, standingPass("3-day pass"))
	announce, err := pt.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = announce.Rollback(t.Context()) }()
	if _, err := eventdb.New(announce).GetPassForUpdate(t.Context(), pass.ID); err != nil { // as announcing will
		t.Fatalf("lock pass: %v", err)
	}
	if _, err := announce.Exec(t.Context(), `UPDATE passes SET status = 'announced', announced_at = now() WHERE id = $1`,
		pass.ID); err != nil {
		t.Fatalf("announce: %v", err)
	}

	done := make(chan error, 1)
	go func() { _, err := pt.prices.Create(t.Context(), pass.ID, adultPrice(130000)); done <- err }()
	waitForALockWait(t, pt.pool)
	if err := announce.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrPassSetupLocked) {
		t.Errorf("got %v, want ErrPassSetupLocked", err)
	}
	checkPassPrices(t, pt, pass.ID)
}

// A change reads the option before it locks the pass, so the option can be deleted in between,
// alone (DELETE /pass-prices/{id}) or with its pass. Once the change holds the pass's lock it
// reads the option again and finds it gone: not found, not a database error.
func TestPassPriceServiceUpdate_DeletedMeanwhile(t *testing.T) {
	for name, deleteIt := range map[string]func(q *eventdb.Queries, pass event.Pass, option event.PassPrice) error{
		"the option": func(q *eventdb.Queries, _ event.Pass, option event.PassPrice) error {
			_, err := q.DeletePassPrice(t.Context(), eventdb.DeletePassPriceParams{ID: option.ID, Version: 1})
			return err
		},
		"its pass": func(q *eventdb.Queries, pass event.Pass, _ event.PassPrice) error {
			_, err := q.DeletePass(t.Context(), eventdb.DeletePassParams{ID: pass.ID, Version: 1})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPassTree(t)
			pass := pt.addPass(t, standingPass("3-day pass"))
			adult := pt.addPrice(t, pass.ID, adultPrice(130000))
			del, err := pt.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = del.Rollback(t.Context()) }()
			q := eventdb.New(del)
			if _, err := q.GetPassForUpdate(t.Context(), pass.ID); err != nil { // as both deletes do
				t.Fatalf("lock pass: %v", err)
			}
			if err := deleteIt(q, pass, adult); err != nil {
				t.Fatalf("delete: %v", err)
			}

			done := make(chan error, 1)
			go func() {
				_, err := pt.prices.Update(t.Context(), adult.ID, 1, func(in *event.PassPriceInput) error { in.Name = "X"; return nil })
				done <- err
			}()
			waitForALockWait(t, pt.pool)
			if err := del.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, event.ErrPassPriceNotFound) {
				t.Errorf("got %v, want ErrPassPriceNotFound", err)
			}
		})
	}
}

// A failing database is reported as itself, never as one of the module's errors.
func TestPassPriceService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	pool := newPool(t)
	prices := event.NewPassPriceService(pool)
	pool.Close()
	id := uuid.New()
	for name, err := range map[string]error{
		"Get":    func() error { _, err := prices.Get(t.Context(), id); return err }(),
		"Create": func() error { _, err := prices.Create(t.Context(), id, adultPrice(1)); return err }(),
		"List":   func() error { _, err := prices.List(t.Context(), id); return err }(),
		"Update": func() error {
			_, err := prices.Update(t.Context(), id, 1, func(*event.PassPriceInput) error { return nil })
			return err
		}(),
		"Delete": prices.Delete(t.Context(), id, 1),
	} {
		if err == nil || errors.Is(err, event.ErrPassPriceNotFound) || errors.Is(err, event.ErrPassNotFound) ||
			errors.Is(err, event.ErrVersionMismatch) {
			t.Errorf("%s: got %v, want the database's error", name, err)
		}
	}
}
