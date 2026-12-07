package event_test

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// tierTree is an eventTree with a draft event in it, and the service to work on its tiers.
type tierTree struct {
	eventTree
	tiers *event.TierService
	event event.Event
}

func newTierTree(t *testing.T) tierTree {
	t.Helper()
	tree := newEventTree(t)
	return tierTree{eventTree: tree, tiers: event.NewTierService(tree.pool),
		event: addEvent(t, tree, show(tree.layout.ID, "Duman", 14))}
}

// tierNamed is a minimal valid standing tier.
func tierNamed(name string) event.TierInput {
	return event.TierInput{Name: name, Kind: event.TierStanding, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaSingle}
}

// addTier creates a tier of the tree's event through the service.
func addTier(t *testing.T, tree tierTree, in event.TierInput) event.Tier {
	t.Helper()
	tier, err := tree.tiers.Create(t.Context(), tree.event.ID, in)
	if err != nil {
		t.Fatalf("Create tier %q: %v", in.Name, err)
	}
	return tier
}

// renameTier is an update that only changes the name.
func renameTier(name string) func(*event.TierInput) error {
	return func(in *event.TierInput) error { in.Name = name; return nil }
}

// checkTiers fails the test unless the event's stored tiers are exactly want, in order.
func checkTiers(t *testing.T, tree tierTree, want ...event.Tier) {
	t.Helper()
	got, err := tree.tiers.List(t.Context(), tree.event.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("stored tiers:\n got  %+v\n want %+v", got, want)
	}
}

func TestTierService_CreateGetUpdateAndDelete(t *testing.T) {
	tree := newTierTree(t)

	created := addTier(t, tree, event.TierInput{Name: " VIP ", Description: new(" With a drink. "),
		Kind: event.TierSeated, PerCustomerLimit: new(2), SoldAs: event.SoldAsSection, SoldVia: event.SoldViaSingle})
	want := event.Tier{ID: created.ID, EventID: tree.event.ID, Name: "VIP", Description: new("With a drink."),
		Kind: event.TierSeated, PerCustomerLimit: new(2), SoldAs: event.SoldAsSection, SoldVia: event.SoldViaSingle,
		Version: 1, CreatedAt: created.CreatedAt, UpdatedAt: created.CreatedAt}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", created, want)
	}
	if got, err := tree.tiers.Get(t.Context(), created.ID); err != nil || !reflect.DeepEqual(got, created) {
		t.Errorf("Get: got %+v, %v; want %+v", got, err, created)
	}

	updated, err := tree.tiers.Update(t.Context(), created.ID, 1, func(in *event.TierInput) error {
		in.Name, in.Description, in.PerCustomerLimit, in.SoldAs = "Gold", nil, nil, event.SoldAsSeat
		return nil
	})
	if err != nil || updated.Name != "Gold" || updated.Description != nil || updated.PerCustomerLimit != nil ||
		updated.SoldAs != event.SoldAsSeat || updated.Kind != event.TierSeated || updated.Version != 2 {
		t.Errorf("Update: got %+v, %v; want the new values, the same kind, version 2", updated, err)
	}
	second := addTier(t, tree, tierNamed("Balcony")) // listed in creation order, not by name
	checkTiers(t, tree, updated, second)

	if err := tree.tiers.Delete(t.Context(), created.ID, 2); err != nil {
		t.Errorf("Delete: %v", err)
	}
	checkTiers(t, tree, second)

	// Deleting the event deletes its tiers.
	if err := tree.events.Delete(t.Context(), tree.event.ID, 1); err != nil {
		t.Fatalf("delete the event: %v", err)
	}
	if _, err := tree.tiers.Get(t.Context(), second.ID); !errors.Is(err, event.ErrTierNotFound) {
		t.Errorf("tier of a deleted event: got %v, want ErrTierNotFound", err)
	}
}

func TestTierService_InvalidInputStoresNothing(t *testing.T) {
	tree := newTierTree(t)
	tier := addTier(t, tree, tierNamed("Floor"))
	bad := event.TierInput{Name: " ", Description: new(strings.Repeat("x", 2001)), PerCustomerLimit: new(0)}
	common := []event.FieldError{
		{Field: "name", Message: "is required"},
		{Field: "description", Message: "must be at most 2000 characters"},
		{Field: "kind", Message: "must be seated or standing"},
		{Field: "per_customer_limit", Message: "must be between 1 and 2147483647"},
		{Field: "sold_as", Message: "must be seat or section"},
		{Field: "sold_via", Message: "must be single, pass_only or shared"},
	}
	onUpdate := append([]event.FieldError(nil), common...)
	onUpdate[2].Message = "can't be changed: delete the tier and create another"

	check := func(what string, err error, want []event.FieldError) {
		t.Helper()
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
			t.Errorf("%s: got %v, want %v", what, err, want)
		}
	}
	_, err := tree.tiers.Create(t.Context(), tree.event.ID, bad)
	check("create", err, common)
	_, err = tree.tiers.Update(t.Context(), tier.ID, 1, func(in *event.TierInput) error { *in = bad; return nil })
	check("update", err, onUpdate)
	_, err = tree.tiers.Create(t.Context(), tree.event.ID, tierNamed(strings.Repeat("x", 101)))
	check("long name", err, []event.FieldError{{Field: "name", Message: "must be at most 100 characters"}})
	checkTiers(t, tree, tier)
}

func TestTierService_Refusals(t *testing.T) {
	tree := newTierTree(t)
	floor, vip := addTier(t, tree, tierNamed("Floor")), addTier(t, tree, tierNamed("VIP"))
	boom := errors.New("boom")

	create := func(eventID uuid.UUID, name string) error {
		_, err := tree.tiers.Create(t.Context(), eventID, tierNamed(name))
		return err
	}
	update := func(id uuid.UUID, version int, change func(*event.TierInput) error) error {
		_, err := tree.tiers.Update(t.Context(), id, version, change)
		return err
	}
	list := func(eventID uuid.UUID) error { _, err := tree.tiers.List(t.Context(), eventID); return err }
	get := func(id uuid.UUID) error { _, err := tree.tiers.Get(t.Context(), id); return err }

	for _, tt := range []struct {
		name string
		got  error
		want error
	}{
		{"create in an unknown event", create(uuid.New(), "X"), event.ErrEventNotFound},
		{"create with a taken name", create(tree.event.ID, "FLOOR"), event.ErrTierNameTaken},
		{"list of an unknown event", list(uuid.New()), event.ErrEventNotFound},
		{"get unknown", get(uuid.New()), event.ErrTierNotFound},
		{"update unknown", update(uuid.New(), 1, renameTier("X")), event.ErrTierNotFound},
		{"update another version", update(floor.ID, 2, renameTier("X")), event.ErrVersionMismatch},
		{"update onto a taken name", update(floor.ID, 1, renameTier("vip")), event.ErrTierNameTaken},
		{"change fails", update(floor.ID, 1, func(*event.TierInput) error { return boom }), boom},
		{"delete unknown", tree.tiers.Delete(t.Context(), uuid.New(), 1), event.ErrTierNotFound},
		{"delete another version", tree.tiers.Delete(t.Context(), floor.ID, 2), event.ErrVersionMismatch},
	} {
		if !errors.Is(tt.got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
	checkTiers(t, tree, floor, vip)
}

// Tiers change until the event is announced. After that every change is refused, whatever version
// it names, and the tiers can still be read.
func TestTierService_ChangesUntilTheEventIsAnnounced(t *testing.T) {
	for status, want := range map[event.EventStatus]error{
		event.EventDraft:     nil,
		event.EventSubmitted: nil,
		event.EventConfirmed: nil,
		event.EventAnnounced: event.ErrTicketSetupLocked,
		event.EventCancelled: event.ErrTicketSetupLocked,
	} {
		t.Run(string(status), func(t *testing.T) {
			tree := newTierTree(t)
			tier := addTier(t, tree, tierNamed("Floor"))
			if status != event.EventDraft {
				setStatus(t, tree.eventTree, tree.event.ID, status)
			}

			if _, err := tree.tiers.Create(t.Context(), tree.event.ID, tierNamed("VIP")); !errors.Is(err, want) {
				t.Errorf("create: got %v, want %v", err, want)
			}
			if want != nil {
				if err := tree.tiers.Delete(t.Context(), tier.ID, 9); !errors.Is(err, want) {
					t.Errorf("delete, stale version: got %v, want %v", err, want)
				}
			}
			if _, err := tree.tiers.Update(t.Context(), tier.ID, 1, renameTier("Pit")); !errors.Is(err, want) {
				t.Errorf("update: got %v, want %v", err, want)
			}
			version := 1
			if want == nil {
				version = 2
			}
			if want != nil {
				checkTiers(t, tree, tier)
			}
			if err := tree.tiers.Delete(t.Context(), tier.ID, version); !errors.Is(err, want) {
				t.Errorf("delete: got %v, want %v", err, want)
			}
		})
	}
}

// How a tier is sold is fixed once it has tickets; everything else still changes.
func TestTierServiceUpdate_SoldAsIsFixedByTickets(t *testing.T) {
	tree := newTierTree(t)
	tier := addTier(t, tree, tierNamed("Floor"))
	if _, err := tree.pool.Exec(t.Context(), `INSERT INTO tickets (event_id, tier_id, kind, section_id)
		SELECT $1, $2, 'standing', id FROM sections WHERE layout_id = $3`,
		tree.event.ID, tier.ID, tree.layout.ID); err != nil {
		t.Fatalf("insert ticket: %v", err)
	}

	_, err := tree.tiers.Update(t.Context(), tier.ID, 1, func(in *event.TierInput) error {
		in.SoldAs = event.SoldAsSection
		return nil
	})
	if !errors.Is(err, event.ErrTierHasTickets) {
		t.Errorf("sold_as: got %v, want ErrTierHasTickets", err)
	}
	if _, err := tree.tiers.Update(t.Context(), tier.ID, 1, renameTier("Pit")); err != nil {
		t.Errorf("rename: %v", err)
	}
}

// Every change waits for an announcement in progress and is then refused. While it waits for the
// event it doesn't hold its tier: the parent is locked before the child.
func TestTierService_WaitsForAnAnnouncementInProgress(t *testing.T) {
	changes := map[string]func(tree tierTree, tier event.Tier) error{
		"create": func(tree tierTree, _ event.Tier) error {
			_, err := tree.tiers.Create(t.Context(), tree.event.ID, tierNamed("VIP"))
			return err
		},
		"update": func(tree tierTree, tier event.Tier) error {
			_, err := tree.tiers.Update(t.Context(), tier.ID, 1, renameTier("Pit"))
			return err
		},
		"delete": func(tree tierTree, tier event.Tier) error { return tree.tiers.Delete(t.Context(), tier.ID, 1) },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			tree := newTierTree(t)
			tier := addTier(t, tree, tierNamed("Floor"))

			announcement, err := tree.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = announcement.Rollback(t.Context()) }()
			if _, err := announcement.Exec(t.Context(), `UPDATE events SET status = 'announced', version = version + 1,
				submitted_at = now(), confirmed_at = now(), announced_at = now() WHERE id = $1`, tree.event.ID); err != nil {
				t.Fatalf("announce: %v", err)
			}

			done := make(chan error, 1) // buffered, so the goroutine never blocks on sending
			go func() { done <- change(tree, tier) }()
			waitForALockWait(t, tree.pool)
			if _, err := announcement.Exec(t.Context(),
				"SELECT 1 FROM ticket_tiers WHERE id = $1 FOR UPDATE NOWAIT", tier.ID); err != nil {
				t.Fatalf("the tier is locked before its event: %v", err)
			}
			if err := announcement.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, event.ErrTicketSetupLocked) {
				t.Errorf("got %v, want ErrTicketSetupLocked", err)
			}
			checkTiers(t, tree, tier)
		})
	}
}

// A change to the tier that commits first is a version mismatch, or a missing tier, not a database
// error: the tier is read again once locked.
func TestTierServiceUpdate_WaitsForAChangeInProgress(t *testing.T) {
	for name, tt := range map[string]struct {
		sql  string
		want error
	}{
		"changed": {"UPDATE ticket_tiers SET version = version + 1 WHERE id = $1", event.ErrVersionMismatch},
		"deleted": {"DELETE FROM ticket_tiers WHERE id = $1", event.ErrTierNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			tree := newTierTree(t)
			tier := addTier(t, tree, tierNamed("Floor"))
			other, err := tree.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = other.Rollback(t.Context()) }()
			if _, err := other.Exec(t.Context(), tt.sql, tier.ID); err != nil {
				t.Fatalf("%s: %v", tt.sql, err)
			}

			done := make(chan error, 1)
			go func() {
				_, err := tree.tiers.Update(t.Context(), tier.ID, 1, renameTier("Pit"))
				done <- err
			}()
			waitForALockWait(t, tree.pool)
			if err := other.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}

// The event, and the tier with it, is deleted while the update waits for the event.
func TestTierServiceUpdate_EventDeletedMeanwhileIsTierNotFound(t *testing.T) {
	tree := newTierTree(t)
	tier := addTier(t, tree, tierNamed("Floor"))
	deletion, err := tree.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = deletion.Rollback(t.Context()) }()
	if n, err := eventdb.New(deletion).DeleteEvent(t.Context(),
		eventdb.DeleteEventParams{ID: tree.event.ID, Version: 1}); n != 1 || err != nil {
		t.Fatalf("delete event: %d, %v", n, err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := tree.tiers.Update(t.Context(), tier.ID, 1, renameTier("Pit"))
		done <- err
	}()
	waitForALockWait(t, tree.pool)
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrTierNotFound) {
		t.Errorf("got %v, want ErrTierNotFound", err)
	}
}

func TestTierServiceCreate_ConcurrentCreatesOfOneNameHaveOneWinner(t *testing.T) {
	tree := newTierTree(t)
	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = tree.tiers.Create(t.Context(), tree.event.ID, tierNamed("Floor")) })
	}
	wg.Wait()

	var won int
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, event.ErrTierNameTaken):
			t.Errorf("got %v, want nil or ErrTierNameTaken", err)
		}
	}
	if won != 1 {
		t.Errorf("%d creates succeeded, want 1", won)
	}
}

func TestTierService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tree := newTierTree(t)
	tier := addTier(t, tree, tierNamed("Floor"))
	tree.pool.Close() // every query now fails; Close may be called again by the cleanup

	for name, call := range map[string]func() error{
		"Get":    func() error { _, err := tree.tiers.Get(t.Context(), tier.ID); return err },
		"Create": func() error { _, err := tree.tiers.Create(t.Context(), tree.event.ID, tierNamed("X")); return err },
		"List":   func() error { _, err := tree.tiers.List(t.Context(), tree.event.ID); return err },
		"Update": func() error { _, err := tree.tiers.Update(t.Context(), tier.ID, 1, renameTier("X")); return err },
		"Delete": func() error { return tree.tiers.Delete(t.Context(), tier.ID, 1) },
	} {
		err := call()
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) {
			t.Errorf("%s: got %v, want a database error", name, err)
		}
		for _, moduleErr := range []error{event.ErrTierNotFound, event.ErrTierNameTaken, event.ErrTierHasTickets,
			event.ErrTicketSetupLocked, event.ErrEventNotFound, event.ErrVersionMismatch} {
			if errors.Is(err, moduleErr) {
				t.Errorf("%s: got %v, want a database error", name, err)
			}
		}
	}
}
