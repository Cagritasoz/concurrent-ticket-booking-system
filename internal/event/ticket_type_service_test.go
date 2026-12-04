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

// ticketTypeTree is an eventTree with a draft event in it, and the service to work on its ticket
// types.
type ticketTypeTree struct {
	eventTree
	types *event.TicketTypeService
	event event.Event
}

func newTicketTypeTree(t *testing.T) ticketTypeTree {
	t.Helper()
	tree := newEventTree(t)
	return ticketTypeTree{eventTree: tree, types: event.NewTicketTypeService(tree.pool),
		event: addEvent(t, tree, show(tree.layout.ID, "Duman", 14))}
}

// typeNamed is a minimal valid public ticket type.
func typeNamed(name string) event.TicketTypeInput {
	return event.TicketTypeInput{Name: name, Visibility: event.VisibilityPublic}
}

// addTicketType creates a ticket type of the tree's event through the service.
func addTicketType(t *testing.T, tree ticketTypeTree, in event.TicketTypeInput) event.TicketType {
	t.Helper()
	ticketType, err := tree.types.Create(t.Context(), tree.event.ID, in)
	if err != nil {
		t.Fatalf("Create ticket type %q: %v", in.Name, err)
	}
	return ticketType
}

// renameTicketType is an update that only changes the name.
func renameTicketType(name string) func(*event.TicketTypeInput) error {
	return func(in *event.TicketTypeInput) error { in.Name = name; return nil }
}

// checkTicketTypes fails the test unless the event's stored ticket types are exactly want, in
// order.
func checkTicketTypes(t *testing.T, tree ticketTypeTree, want ...event.TicketType) {
	t.Helper()
	got, err := tree.types.List(t.Context(), tree.event.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("stored ticket types:\n got  %+v\n want %+v", got, want)
	}
}

func TestTicketTypeService_CreateGetUpdateAndDelete(t *testing.T) {
	tree := newTicketTypeTree(t)

	created := addTicketType(t, tree, event.TicketTypeInput{Name: " Student ",
		Description: new(" With a valid student ID. "), Visibility: event.VisibilityPublic})
	want := event.TicketType{ID: created.ID, EventID: tree.event.ID, Name: "Student",
		Description: new("With a valid student ID."), Visibility: event.VisibilityPublic,
		Version: 1, CreatedAt: created.CreatedAt, UpdatedAt: created.CreatedAt}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("Create returned\n %+v\nwant\n %+v", created, want)
	}
	if got, err := tree.types.Get(t.Context(), created.ID); err != nil || !reflect.DeepEqual(got, created) {
		t.Errorf("Get: got %+v, %v; want %+v", got, err, created)
	}

	updated, err := tree.types.Update(t.Context(), created.ID, 1, func(in *event.TicketTypeInput) error {
		in.Name, in.Description, in.Visibility = "Comp", nil, event.VisibilityAdmin
		return nil
	})
	if err != nil || updated.Name != "Comp" || updated.Description != nil ||
		updated.Visibility != event.VisibilityAdmin || updated.Version != 2 {
		t.Errorf("Update: got %+v, %v; want the new values, version 2", updated, err)
	}
	second := addTicketType(t, tree, typeNamed("Adult")) // listed in creation order, not by name
	checkTicketTypes(t, tree, updated, second)

	if err := tree.types.Delete(t.Context(), created.ID, 2); err != nil {
		t.Errorf("Delete: %v", err)
	}
	checkTicketTypes(t, tree, second)

	// Deleting the event deletes its ticket types.
	if err := tree.events.Delete(t.Context(), tree.event.ID, 1); err != nil {
		t.Fatalf("delete the event: %v", err)
	}
	if _, err := tree.types.Get(t.Context(), second.ID); !errors.Is(err, event.ErrTicketTypeNotFound) {
		t.Errorf("ticket type of a deleted event: got %v, want ErrTicketTypeNotFound", err)
	}
}

func TestTicketTypeService_InvalidInputStoresNothing(t *testing.T) {
	tree := newTicketTypeTree(t)
	ticketType := addTicketType(t, tree, typeNamed("Adult"))
	bad := event.TicketTypeInput{Name: " ", Description: new(strings.Repeat("x", 2001)), Visibility: "secret"}
	want := []event.FieldError{
		{Field: "name", Message: "is required"},
		{Field: "description", Message: "must be at most 2000 characters"},
		{Field: "visibility", Message: "must be public or admin"},
	}

	check := func(what string, err error, want []event.FieldError) {
		t.Helper()
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
			t.Errorf("%s: got %v, want %v", what, err, want)
		}
	}
	_, err := tree.types.Create(t.Context(), tree.event.ID, bad)
	check("create", err, want)
	_, err = tree.types.Update(t.Context(), ticketType.ID, 1, func(in *event.TicketTypeInput) error { *in = bad; return nil })
	check("update", err, want)
	_, err = tree.types.Create(t.Context(), tree.event.ID, typeNamed(strings.Repeat("x", 101)))
	check("long name", err, []event.FieldError{{Field: "name", Message: "must be at most 100 characters"}})
	checkTicketTypes(t, tree, ticketType)
}

func TestTicketTypeService_Refusals(t *testing.T) {
	tree := newTicketTypeTree(t)
	adult, student := addTicketType(t, tree, typeNamed("Adult")), addTicketType(t, tree, typeNamed("Student"))
	boom := errors.New("boom")

	create := func(eventID uuid.UUID, name string) error {
		_, err := tree.types.Create(t.Context(), eventID, typeNamed(name))
		return err
	}
	update := func(id uuid.UUID, version int, change func(*event.TicketTypeInput) error) error {
		_, err := tree.types.Update(t.Context(), id, version, change)
		return err
	}
	list := func(eventID uuid.UUID) error { _, err := tree.types.List(t.Context(), eventID); return err }
	get := func(id uuid.UUID) error { _, err := tree.types.Get(t.Context(), id); return err }

	for _, tt := range []struct {
		name string
		got  error
		want error
	}{
		{"create in an unknown event", create(uuid.New(), "X"), event.ErrEventNotFound},
		{"create with a taken name", create(tree.event.ID, "ADULT"), event.ErrTicketTypeNameTaken},
		{"list of an unknown event", list(uuid.New()), event.ErrEventNotFound},
		{"get unknown", get(uuid.New()), event.ErrTicketTypeNotFound},
		{"update unknown", update(uuid.New(), 1, renameTicketType("X")), event.ErrTicketTypeNotFound},
		{"update another version", update(adult.ID, 2, renameTicketType("X")), event.ErrVersionMismatch},
		{"update onto a taken name", update(adult.ID, 1, renameTicketType("student")), event.ErrTicketTypeNameTaken},
		{"change fails", update(adult.ID, 1, func(*event.TicketTypeInput) error { return boom }), boom},
		{"delete unknown", tree.types.Delete(t.Context(), uuid.New(), 1), event.ErrTicketTypeNotFound},
		{"delete another version", tree.types.Delete(t.Context(), adult.ID, 2), event.ErrVersionMismatch},
	} {
		if !errors.Is(tt.got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
	checkTicketTypes(t, tree, adult, student)
}

// Ticket types change until the event is announced. After that every change is refused, whatever
// version it names, and the types can still be read.
func TestTicketTypeService_ChangesUntilTheEventIsAnnounced(t *testing.T) {
	for status, want := range map[event.EventStatus]error{
		event.EventDraft:     nil,
		event.EventSubmitted: nil,
		event.EventConfirmed: nil,
		event.EventAnnounced: event.ErrTicketSetupLocked,
		event.EventCancelled: event.ErrTicketSetupLocked,
	} {
		t.Run(string(status), func(t *testing.T) {
			tree := newTicketTypeTree(t)
			ticketType := addTicketType(t, tree, typeNamed("Adult"))
			if status != event.EventDraft {
				setStatus(t, tree.eventTree, tree.event.ID, status)
			}

			if _, err := tree.types.Create(t.Context(), tree.event.ID, typeNamed("Student")); !errors.Is(err, want) {
				t.Errorf("create: got %v, want %v", err, want)
			}
			if want != nil {
				if err := tree.types.Delete(t.Context(), ticketType.ID, 9); !errors.Is(err, want) {
					t.Errorf("delete, stale version: got %v, want %v", err, want)
				}
			}
			if _, err := tree.types.Update(t.Context(), ticketType.ID, 1, renameTicketType("Senior")); !errors.Is(err, want) {
				t.Errorf("update: got %v, want %v", err, want)
			}
			version := 1
			if want == nil {
				version = 2
			} else {
				checkTicketTypes(t, tree, ticketType)
			}
			if err := tree.types.Delete(t.Context(), ticketType.ID, version); !errors.Is(err, want) {
				t.Errorf("delete: got %v, want %v", err, want)
			}
		})
	}
}

// Every change waits for an announcement in progress and is then refused. While it waits for the
// event it doesn't hold its ticket type: the parent is locked before the child.
func TestTicketTypeService_WaitsForAnAnnouncementInProgress(t *testing.T) {
	changes := map[string]func(tree ticketTypeTree, ticketType event.TicketType) error{
		"create": func(tree ticketTypeTree, _ event.TicketType) error {
			_, err := tree.types.Create(t.Context(), tree.event.ID, typeNamed("Student"))
			return err
		},
		"update": func(tree ticketTypeTree, ticketType event.TicketType) error {
			_, err := tree.types.Update(t.Context(), ticketType.ID, 1, renameTicketType("Senior"))
			return err
		},
		"delete": func(tree ticketTypeTree, ticketType event.TicketType) error {
			return tree.types.Delete(t.Context(), ticketType.ID, 1)
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			tree := newTicketTypeTree(t)
			ticketType := addTicketType(t, tree, typeNamed("Adult"))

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
			go func() { done <- change(tree, ticketType) }()
			waitForALockWait(t, tree.pool)
			if _, err := announcement.Exec(t.Context(),
				"SELECT 1 FROM ticket_types WHERE id = $1 FOR UPDATE NOWAIT", ticketType.ID); err != nil {
				t.Fatalf("the ticket type is locked before its event: %v", err)
			}
			if err := announcement.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, event.ErrTicketSetupLocked) {
				t.Errorf("got %v, want ErrTicketSetupLocked", err)
			}
			checkTicketTypes(t, tree, ticketType)
		})
	}
}

// A change to the ticket type that commits first is a version mismatch, or a missing type, not a
// database error: the type is read again once locked.
func TestTicketTypeServiceUpdate_WaitsForAChangeInProgress(t *testing.T) {
	for name, tt := range map[string]struct {
		sql  string
		want error
	}{
		"changed": {"UPDATE ticket_types SET version = version + 1 WHERE id = $1", event.ErrVersionMismatch},
		"deleted": {"DELETE FROM ticket_types WHERE id = $1", event.ErrTicketTypeNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			tree := newTicketTypeTree(t)
			ticketType := addTicketType(t, tree, typeNamed("Adult"))
			other, err := tree.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = other.Rollback(t.Context()) }()
			if _, err := other.Exec(t.Context(), tt.sql, ticketType.ID); err != nil {
				t.Fatalf("%s: %v", tt.sql, err)
			}

			done := make(chan error, 1)
			go func() {
				_, err := tree.types.Update(t.Context(), ticketType.ID, 1, renameTicketType("Senior"))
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

// The event, and the ticket type with it, is deleted while the update waits for the event.
func TestTicketTypeServiceUpdate_EventDeletedMeanwhileIsTicketTypeNotFound(t *testing.T) {
	tree := newTicketTypeTree(t)
	ticketType := addTicketType(t, tree, typeNamed("Adult"))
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
		_, err := tree.types.Update(t.Context(), ticketType.ID, 1, renameTicketType("Senior"))
		done <- err
	}()
	waitForALockWait(t, tree.pool)
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrTicketTypeNotFound) {
		t.Errorf("got %v, want ErrTicketTypeNotFound", err)
	}
}

func TestTicketTypeServiceCreate_ConcurrentCreatesOfOneNameHaveOneWinner(t *testing.T) {
	tree := newTicketTypeTree(t)
	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = tree.types.Create(t.Context(), tree.event.ID, typeNamed("Adult")) })
	}
	wg.Wait()

	var won int
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, event.ErrTicketTypeNameTaken):
			t.Errorf("got %v, want nil or ErrTicketTypeNameTaken", err)
		}
	}
	if won != 1 {
		t.Errorf("%d creates succeeded, want 1", won)
	}
}

func TestTicketTypeService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tree := newTicketTypeTree(t)
	ticketType := addTicketType(t, tree, typeNamed("Adult"))
	tree.pool.Close() // every query now fails; Close may be called again by the cleanup

	for name, call := range map[string]func() error{
		"Get": func() error { _, err := tree.types.Get(t.Context(), ticketType.ID); return err },
		"Create": func() error {
			_, err := tree.types.Create(t.Context(), tree.event.ID, typeNamed("X"))
			return err
		},
		"List": func() error { _, err := tree.types.List(t.Context(), tree.event.ID); return err },
		"Update": func() error {
			_, err := tree.types.Update(t.Context(), ticketType.ID, 1, renameTicketType("X"))
			return err
		},
		"Delete": func() error { return tree.types.Delete(t.Context(), ticketType.ID, 1) },
	} {
		err := call()
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) {
			t.Errorf("%s: got %v, want a database error", name, err)
		}
		for _, moduleErr := range []error{event.ErrTicketTypeNotFound, event.ErrTicketTypeNameTaken,
			event.ErrTicketSetupLocked, event.ErrEventNotFound, event.ErrVersionMismatch} {
			if errors.Is(err, moduleErr) {
				t.Errorf("%s: got %v, want a database error", name, err)
			}
		}
	}
}
