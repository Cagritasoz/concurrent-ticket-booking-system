package event_test

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// priceTree is an eventTree with a draft event in it that has a tier and a ticket type, and the
// services to work on them.
type priceTree struct {
	eventTree
	tiers  *event.TierService
	types  *event.TicketTypeService
	prices *event.TierPriceService
	event  event.Event
	tier   event.Tier
	adult  event.TicketType
}

func newPriceTree(t *testing.T) priceTree {
	t.Helper()
	tree := newEventTree(t)
	p := priceTree{eventTree: tree, tiers: event.NewTierService(tree.pool),
		types: event.NewTicketTypeService(tree.pool), prices: event.NewTierPriceService(tree.pool),
		event: addEvent(t, tree, show(tree.layout.ID, "Duman", 14))}
	p.tier = p.addTier(t, "Floor")
	p.adult = p.addType(t, "Adult")
	return p
}

func (p priceTree) addTier(t *testing.T, name string) event.Tier {
	t.Helper()
	tier, err := p.tiers.Create(t.Context(), p.event.ID, tierNamed(name))
	if err != nil {
		t.Fatalf("Create tier %q: %v", name, err)
	}
	return tier
}

func (p priceTree) addType(t *testing.T, name string) event.TicketType {
	t.Helper()
	ticketType, err := p.types.Create(t.Context(), p.event.ID, typeNamed(name))
	if err != nil {
		t.Fatalf("Create ticket type %q: %v", name, err)
	}
	return ticketType
}

// addPrice prices the ticket type in the tier through the service.
func (p priceTree) addPrice(t *testing.T, tier event.Tier, ticketType event.TicketType, amount int64) event.TierPrice {
	t.Helper()
	price, err := p.prices.Create(t.Context(), tier.ID, event.TierPriceInput{TicketTypeID: ticketType.ID, Amount: new(amount)})
	if err != nil {
		t.Fatalf("Create price of %s in %s: %v", ticketType.Name, tier.Name, err)
	}
	return price
}

// setAmount is an update that sets the amount.
func setAmount(amount int64) func(**int64) error {
	return func(a **int64) error { *a = new(amount); return nil }
}

// checkPrices fails the test unless the event's stored prices are exactly want, in order.
func checkPrices(t *testing.T, p priceTree, want ...event.TierPrice) {
	t.Helper()
	got, err := p.prices.List(t.Context(), p.event.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("stored prices:\n got  %+v\n want %+v", got, want)
	}
}

func TestTierPriceService_CreateGetListUpdateAndDelete(t *testing.T) {
	p := newPriceTree(t)
	balcony, student := p.addTier(t, "Balcony"), p.addType(t, "Student")

	created := p.addPrice(t, p.tier, p.adult, 45000)
	want := event.TierPrice{TierID: p.tier.ID, TicketTypeID: p.adult.ID, EventID: p.event.ID, Amount: 45000,
		Version: 1, CreatedAt: created.CreatedAt, UpdatedAt: created.CreatedAt}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", created, want)
	}
	if got, err := p.prices.Get(t.Context(), p.tier.ID, p.adult.ID); err != nil || !reflect.DeepEqual(got, created) {
		t.Errorf("Get: got %+v, %v; want %+v", got, err, created)
	}

	updated, err := p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, setAmount(0))
	if err != nil || updated.Amount != 0 || updated.Version != 2 {
		t.Errorf("Update: got %+v, %v; want 0 (free), version 2", updated, err)
	}
	// Listed by tier, then by ticket type, each in creation order.
	balconyStudent, balconyAdult := p.addPrice(t, balcony, student, 2), p.addPrice(t, balcony, p.adult, 1)
	floorStudent := p.addPrice(t, p.tier, student, 3)
	checkPrices(t, p, updated, floorStudent, balconyAdult, balconyStudent)

	if err := p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, 2); err != nil {
		t.Errorf("Delete: %v", err)
	}
	checkPrices(t, p, floorStudent, balconyAdult, balconyStudent)

	// Deleting a tier or a ticket type deletes its prices.
	if err := p.tiers.Delete(t.Context(), balcony.ID, 1); err != nil {
		t.Fatalf("delete tier: %v", err)
	}
	if err := p.types.Delete(t.Context(), student.ID, 1); err != nil {
		t.Fatalf("delete ticket type: %v", err)
	}
	checkPrices(t, p)
}

// The amount is required, never 0 by default, and between 0 (free) and MaxPriceAmount.
func TestTierPriceService_AmountLimits(t *testing.T) {
	p := newPriceTree(t)
	student := p.addType(t, "Student")
	outOfRange := []event.FieldError{{Field: "amount", Message: "must be between 0 and 99999999"}}
	missing := []event.FieldError{{Field: "amount", Message: "is required"}}
	check := func(what string, err error, want []event.FieldError) {
		t.Helper()
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
			t.Errorf("%s: got %v, want %v", what, err, want)
		}
	}
	create := func(amount *int64) error {
		_, err := p.prices.Create(t.Context(), p.tier.ID, event.TierPriceInput{TicketTypeID: p.adult.ID, Amount: amount})
		return err
	}

	check("create -1", create(new(int64(-1))), outOfRange)
	check("create too much", create(new(int64(event.MaxPriceAmount+1))), outOfRange)
	check("create without an amount", create(nil), missing)
	free := p.addPrice(t, p.tier, p.adult, 0)
	p.addPrice(t, p.tier, student, event.MaxPriceAmount)

	_, err := p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, setAmount(-5))
	check("update -5", err, outOfRange)
	_, err = p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, func(a **int64) error { *a = nil; return nil })
	check("update to nil", err, missing)
	if got, _ := p.prices.Get(t.Context(), p.tier.ID, p.adult.ID); !reflect.DeepEqual(got, free) {
		t.Errorf("after refused updates: got %+v, want %+v", got, free)
	}
}

func TestTierPriceService_Refusals(t *testing.T) {
	p := newPriceTree(t)
	price := p.addPrice(t, p.tier, p.adult, 45000)
	student := p.addType(t, "Student")
	other := newPriceTree(t) // another event, with its own tier and type
	boom := errors.New("boom")
	unknownType := []event.FieldError{{Field: "ticket_type_id", Message: "no ticket type of this event has this id"}}

	create := func(tierID, typeID uuid.UUID) error {
		_, err := p.prices.Create(t.Context(), tierID, event.TierPriceInput{TicketTypeID: typeID, Amount: new(int64(100))})
		return err
	}
	update := func(tierID, typeID uuid.UUID, version int, change func(**int64) error) error {
		_, err := p.prices.Update(t.Context(), tierID, typeID, version, change)
		return err
	}
	get := func(tierID, typeID uuid.UUID) error { _, err := p.prices.Get(t.Context(), tierID, typeID); return err }
	list := func(eventID uuid.UUID) error { _, err := p.prices.List(t.Context(), eventID); return err }

	for _, tt := range []struct {
		name string
		got  error
		want error
	}{
		{"create in an unknown tier", create(uuid.New(), p.adult.ID), event.ErrTierNotFound},
		{"create a price the pair has", create(p.tier.ID, p.adult.ID), event.ErrTierPriceExists},
		{"list of an unknown event", list(uuid.New()), event.ErrEventNotFound},
		{"get a type without a price", get(p.tier.ID, student.ID), event.ErrTierPriceNotFound},
		{"get an unknown tier", get(uuid.New(), p.adult.ID), event.ErrTierPriceNotFound},
		{"update unknown", update(p.tier.ID, student.ID, 1, setAmount(1)), event.ErrTierPriceNotFound},
		{"update another version", update(p.tier.ID, p.adult.ID, 2, setAmount(1)), event.ErrVersionMismatch},
		{"change fails", update(p.tier.ID, p.adult.ID, 1, func(**int64) error { return boom }), boom},
		{"delete unknown", p.prices.Delete(t.Context(), p.tier.ID, student.ID, 1), event.ErrTierPriceNotFound},
		{"delete another version", p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, 2), event.ErrVersionMismatch},
	} {
		if !errors.Is(tt.got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
	// A ticket type of another event, or none, is a field error: the tier in the URL exists.
	for name, typeID := range map[string]uuid.UUID{"another event's type": other.adult.ID, "an unknown type": uuid.New()} {
		var invalid *event.ValidationError
		if err := create(p.tier.ID, typeID); !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, unknownType) {
			t.Errorf("%s: got %v, want %v", name, err, unknownType)
		}
	}
	checkPrices(t, p, price)
}

// Prices change until the event is announced. After that every change is refused, whatever
// version it names, and the prices can still be read.
func TestTierPriceService_ChangesUntilTheEventIsAnnounced(t *testing.T) {
	for status, want := range map[event.EventStatus]error{
		event.EventDraft:     nil,
		event.EventSubmitted: nil,
		event.EventConfirmed: nil,
		event.EventAnnounced: event.ErrTicketSetupLocked,
		event.EventCancelled: event.ErrTicketSetupLocked,
	} {
		t.Run(string(status), func(t *testing.T) {
			p := newPriceTree(t)
			price := p.addPrice(t, p.tier, p.adult, 45000)
			student := p.addType(t, "Student")
			if status != event.EventDraft {
				setStatus(t, p.eventTree, p.event.ID, status)
			}

			if _, err := p.prices.Create(t.Context(), p.tier.ID,
				event.TierPriceInput{TicketTypeID: student.ID, Amount: new(int64(1))}); !errors.Is(err, want) {
				t.Errorf("create: got %v, want %v", err, want)
			}
			if want != nil {
				if err := p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, 9); !errors.Is(err, want) {
					t.Errorf("delete, stale version: got %v, want %v", err, want)
				}
			}
			if _, err := p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, setAmount(500)); !errors.Is(err, want) {
				t.Errorf("update: got %v, want %v", err, want)
			}
			version := 1
			if want == nil {
				version = 2
			} else {
				checkPrices(t, p, price)
			}
			if err := p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, version); !errors.Is(err, want) {
				t.Errorf("delete: got %v, want %v", err, want)
			}
		})
	}
}

// Every change waits for an announcement in progress and is then refused. While it waits for the
// event it doesn't hold its price: the parent is locked before the child.
func TestTierPriceService_WaitsForAnAnnouncementInProgress(t *testing.T) {
	// student has no price yet: create prices it.
	changes := map[string]func(p priceTree, student event.TicketType) error{
		"create": func(p priceTree, student event.TicketType) error {
			_, err := p.prices.Create(t.Context(), p.tier.ID, event.TierPriceInput{TicketTypeID: student.ID, Amount: new(int64(1))})
			return err
		},
		"update": func(p priceTree, _ event.TicketType) error {
			_, err := p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, setAmount(500))
			return err
		},
		"delete": func(p priceTree, _ event.TicketType) error {
			return p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, 1)
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			p := newPriceTree(t)
			price := p.addPrice(t, p.tier, p.adult, 45000)
			student := p.addType(t, "Student")

			announcement, err := p.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = announcement.Rollback(t.Context()) }()
			if _, err := announcement.Exec(t.Context(), `UPDATE events SET status = 'announced', version = version + 1,
				submitted_at = now(), confirmed_at = now(), announced_at = now() WHERE id = $1`, p.event.ID); err != nil {
				t.Fatalf("announce: %v", err)
			}

			done := make(chan error, 1) // buffered, so the goroutine never blocks on sending
			go func() { done <- change(p, student) }()
			waitForALockWait(t, p.pool)
			if _, err := announcement.Exec(t.Context(), `SELECT 1 FROM tier_prices
				WHERE tier_id = $1 AND ticket_type_id = $2 FOR UPDATE NOWAIT`, p.tier.ID, p.adult.ID); err != nil {
				t.Fatalf("the price is locked before its event: %v", err)
			}
			if err := announcement.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, event.ErrTicketSetupLocked) {
				t.Errorf("got %v, want ErrTicketSetupLocked", err)
			}
			checkPrices(t, p, price)
		})
	}
}

// A tier deleted while a price for it waits for the event is ErrTierNotFound, not a database
// error: the price's foreign key finds the tier gone.
func TestTierPriceServiceCreate_TierDeletedMeanwhileIsTierNotFound(t *testing.T) {
	p := newPriceTree(t)
	deletion, err := p.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = deletion.Rollback(t.Context()) }()
	q := eventdb.New(deletion)
	if _, err := q.GetEventForUpdate(t.Context(), p.event.ID); err != nil { // as TierService.Delete does
		t.Fatalf("lock event: %v", err)
	}
	if n, err := q.DeleteTier(t.Context(), eventdb.DeleteTierParams{ID: p.tier.ID, Version: 1}); n != 1 || err != nil {
		t.Fatalf("delete tier: %d, %v", n, err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := p.prices.Create(t.Context(), p.tier.ID, event.TierPriceInput{TicketTypeID: p.adult.ID, Amount: new(int64(1))})
		done <- err
	}()
	waitForALockWait(t, p.pool)
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrTierNotFound) {
		t.Errorf("got %v, want ErrTierNotFound", err)
	}
}

// A change to the price that commits first is a version mismatch, or a missing price: the price is
// read again once locked.
func TestTierPriceServiceUpdate_WaitsForAChangeInProgress(t *testing.T) {
	for name, tt := range map[string]struct {
		sql  string
		want error
	}{
		"changed": {"UPDATE tier_prices SET version = version + 1 WHERE tier_id = $1 AND ticket_type_id = $2", event.ErrVersionMismatch},
		"deleted": {"DELETE FROM tier_prices WHERE tier_id = $1 AND ticket_type_id = $2", event.ErrTierPriceNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPriceTree(t)
			p.addPrice(t, p.tier, p.adult, 45000)
			other, err := p.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = other.Rollback(t.Context()) }()
			if _, err := other.Exec(t.Context(), tt.sql, p.tier.ID, p.adult.ID); err != nil {
				t.Fatalf("%s: %v", tt.sql, err)
			}

			done := make(chan error, 1)
			go func() {
				_, err := p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, setAmount(500))
				done <- err
			}()
			waitForALockWait(t, p.pool)
			if err := other.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestTierPriceServiceCreate_ConcurrentCreatesOfOnePairHaveOneWinner(t *testing.T) {
	p := newPriceTree(t)
	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, errs[i] = p.prices.Create(t.Context(), p.tier.ID, event.TierPriceInput{TicketTypeID: p.adult.ID, Amount: new(int64(i))})
		})
	}
	wg.Wait()

	var won int
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, event.ErrTierPriceExists):
			t.Errorf("got %v, want nil or ErrTierPriceExists", err)
		}
	}
	if won != 1 {
		t.Errorf("%d creates succeeded, want 1", won)
	}
}

// An event with prices keeps its currency; everything else, the currency included while there
// are no prices, still changes.
func TestEventServiceUpdate_CurrencyIsFixedByPrices(t *testing.T) {
	p := newPriceTree(t)
	setCurrency := func(currency string) func(*event.EventInput) error {
		return func(in *event.EventInput) error { in.Currency = currency; return nil }
	}

	moved, err := p.events.Update(t.Context(), p.event.ID, 1, setCurrency("EUR"))
	if err != nil || moved.Currency != "EUR" {
		t.Fatalf("without prices: got %+v, %v; want EUR", moved, err)
	}
	p.addPrice(t, p.tier, p.adult, 45000)
	if _, err := p.events.Update(t.Context(), p.event.ID, 2, setCurrency("TRY")); !errors.Is(err, event.ErrEventHasPrices) {
		t.Errorf("with prices: got %v, want ErrEventHasPrices", err)
	}
	if _, err := p.events.Update(t.Context(), p.event.ID, 2, func(in *event.EventInput) error {
		in.Name = "Duman, second night"
		return nil
	}); err != nil {
		t.Errorf("rename with prices: %v", err)
	}
}

func TestTierPriceService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	p := newPriceTree(t)
	p.addPrice(t, p.tier, p.adult, 45000)
	p.pool.Close() // every query now fails; Close may be called again by the cleanup

	for name, call := range map[string]func() error{
		"Get": func() error { _, err := p.prices.Get(t.Context(), p.tier.ID, p.adult.ID); return err },
		"Create": func() error {
			_, err := p.prices.Create(t.Context(), p.tier.ID, event.TierPriceInput{TicketTypeID: p.adult.ID, Amount: new(int64(1))})
			return err
		},
		"List": func() error { _, err := p.prices.List(t.Context(), p.event.ID); return err },
		"Update": func() error {
			_, err := p.prices.Update(t.Context(), p.tier.ID, p.adult.ID, 1, setAmount(1))
			return err
		},
		"Delete": func() error { return p.prices.Delete(t.Context(), p.tier.ID, p.adult.ID, 1) },
	} {
		err := call()
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) {
			t.Errorf("%s: got %v, want a database error", name, err)
		}
		for _, moduleErr := range []error{event.ErrTierPriceNotFound, event.ErrTierPriceExists, event.ErrTierNotFound,
			event.ErrTicketSetupLocked, event.ErrEventNotFound, event.ErrVersionMismatch} {
			if errors.Is(err, moduleErr) {
				t.Errorf("%s: got %v, want a database error", name, err)
			}
		}
	}
}
