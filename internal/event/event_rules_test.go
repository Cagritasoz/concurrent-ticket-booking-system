package event_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The rules events bring to the venue tree (M1 step 8): what blocks deactivating, archiving and
// deleting what an event is in, and changing a venue's place.

// eventWith stores an event in the tree's layout and moves it to the status. past puts it last
// year (the service only creates future events, so it is stored with the query); otherwise it is
// in March 2027 on the given day.
func eventWith(t *testing.T, tree eventTree, status event.EventStatus, past bool, day int) event.Event {
	t.Helper()
	var e event.Event
	if past {
		row, err := eventdb.New(tree.pool).CreateEvent(t.Context(), eventdb.CreateEventParams{
			LayoutID: tree.layout.ID, HallID: tree.hall.ID, Name: "past",
			StartsAt: time.Date(2025, 5, day, 20, 0, 0, 0, time.UTC), EndsAt: time.Date(2025, 5, day, 23, 0, 0, 0, time.UTC),
			Currency: "TRY",
		})
		if err != nil {
			t.Fatalf("CreateEvent: %v", err)
		}
		e.ID = row.ID
	} else {
		e = addEvent(t, tree, show(tree.layout.ID, string(status), day))
	}
	if status != event.EventDraft {
		setStatus(t, tree, e.ID, status)
	}
	return e
}

// currentLayout, currentHall and currentVenue read the tree's rows again, for their version.
func currentLayout(t *testing.T, tree eventTree) event.Layout {
	t.Helper()
	l, err := tree.layouts.Get(t.Context(), tree.layout.ID)
	if err != nil {
		t.Fatalf("Get layout: %v", err)
	}
	return l
}

func currentHall(t *testing.T, tree eventTree) event.Hall {
	t.Helper()
	h, err := tree.halls.Get(t.Context(), tree.hall.ID)
	if err != nil {
		t.Fatalf("Get hall: %v", err)
	}
	return h
}

func currentVenue(t *testing.T, tree eventTree) event.Venue {
	t.Helper()
	v, err := tree.venues.Get(t.Context(), tree.hall.VenueID)
	if err != nil {
		t.Fatalf("Get venue: %v", err)
	}
	return v
}

// Deactivating takes a layout back to a draft to change its sections. Draft events don't block
// it; an event past the draft stage does, past and cancelled ones too: the venue was asked for
// this setup, or agreed to it and it is frozen.
func TestDeactivateLayout_RefusedOnceAnEventLeftTheDraftStage(t *testing.T) {
	tests := []struct {
		name   string
		status event.EventStatus
		past   bool
		want   error
	}{
		{"draft", event.EventDraft, false, nil},
		{"submitted", event.EventSubmitted, false, event.ErrLayoutHasEventsPastDraft},
		{"confirmed", event.EventConfirmed, false, event.ErrLayoutHasEventsPastDraft},
		{"announced, already over", event.EventAnnounced, true, event.ErrLayoutHasEventsPastDraft},
		{"cancelled", event.EventCancelled, false, event.ErrLayoutHasEventsPastDraft},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree := newEventTree(t)
			eventWith(t, tree, tt.status, tt.past, 14)
			layout := currentLayout(t, tree)

			_, err := tree.layouts.Deactivate(t.Context(), layout.ID, layout.Version)
			if !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}

// Archiving is refused while an upcoming event is held there, at every level of the tree; past,
// cancelled and draft events don't block it, since archiving keeps history.
func TestArchive_RefusedWhileAnUpcomingEventIsHeld(t *testing.T) {
	archives := map[string]func(t *testing.T, tree eventTree) error{
		"layout": func(t *testing.T, tree eventTree) error {
			l := currentLayout(t, tree)
			_, err := tree.layouts.Archive(t.Context(), l.ID, l.Version)
			return err
		},
		"hall": func(t *testing.T, tree eventTree) error {
			h := currentHall(t, tree)
			_, err := tree.halls.Archive(t.Context(), h.ID, h.Version)
			return err
		},
		"venue": func(t *testing.T, tree eventTree) error {
			v := currentVenue(t, tree)
			_, err := tree.venues.Archive(t.Context(), v.ID, v.Version)
			return err
		},
	}
	for level, archive := range archives {
		t.Run(level, func(t *testing.T) {
			for _, tt := range []struct {
				name   string
				status event.EventStatus
				past   bool
				want   error
			}{
				{"submitted", event.EventSubmitted, false, event.ErrHasUpcomingEvents},
				{"announced", event.EventAnnounced, false, event.ErrHasUpcomingEvents},
				{"announced, already over", event.EventAnnounced, true, nil},
				{"cancelled", event.EventCancelled, false, nil},
				{"draft", event.EventDraft, false, nil},
			} {
				t.Run(tt.name, func(t *testing.T) {
					tree := newEventTree(t)
					eventWith(t, tree, tt.status, tt.past, 14)
					if err := archive(t, tree); !errors.Is(err, tt.want) {
						t.Errorf("got %v, want %v", err, tt.want)
					}
				})
			}
		})
	}
}

// Delete is for what nothing uses: any event, a draft too, keeps its layout, hall and venue, which
// are archived instead.
func TestDelete_RefusedWhileAnyEventIsIn(t *testing.T) {
	tree := newEventTree(t)
	e := eventWith(t, tree, event.EventDraft, false, 14)

	l := currentLayout(t, tree)
	if err := tree.layouts.Delete(t.Context(), l.ID, l.Version); !errors.Is(err, event.ErrUsedByEvents) {
		t.Errorf("layout: got %v, want ErrUsedByEvents", err)
	}
	h := currentHall(t, tree)
	if err := tree.halls.Delete(t.Context(), h.ID, h.Version); !errors.Is(err, event.ErrUsedByEvents) {
		t.Errorf("hall: got %v, want ErrUsedByEvents", err)
	}
	v := currentVenue(t, tree)
	if err := tree.venues.Delete(t.Context(), v.ID, v.Version); !errors.Is(err, event.ErrUsedByEvents) {
		t.Errorf("venue: got %v, want ErrUsedByEvents", err)
	}

	// Once the draft is gone, they can be deleted.
	if err := tree.events.Delete(t.Context(), e.ID, 1); err != nil {
		t.Fatalf("delete the draft: %v", err)
	}
	if err := tree.venues.Delete(t.Context(), v.ID, v.Version); err != nil {
		t.Errorf("venue after the draft is deleted: %v", err)
	}
}

// Once a confirmed event is in the venue, its place (address, location, time zone) can't change;
// its name and description still can. A submitted event alone doesn't lock it: the venue hasn't
// agreed yet.
func TestVenueUpdate_PlaceIsLockedByConfirmedEvents(t *testing.T) {
	changes := map[string]func(in *event.VenueInput){
		"address":   func(in *event.VenueInput) { in.Address.City = "Ankara" },
		"location":  func(in *event.VenueInput) { in.Location = &event.Location{Latitude: 39.9, Longitude: 32.8} },
		"time zone": func(in *event.VenueInput) { in.TimeZone = "Europe/Berlin" },
	}

	tree := newEventTree(t)
	eventWith(t, tree, event.EventSubmitted, false, 14)
	for name, change := range changes {
		v := currentVenue(t, tree)
		if _, err := tree.venues.Update(t.Context(), v.ID, v.Version, func(in *event.VenueInput) error {
			change(in)
			return nil
		}); err != nil {
			t.Errorf("%s with only a submitted event: %v", name, err)
		}
	}

	tree = newEventTree(t)
	eventWith(t, tree, event.EventAnnounced, true, 14) // over already: it still took place there
	for name, change := range changes {
		v := currentVenue(t, tree)
		_, err := tree.venues.Update(t.Context(), v.ID, v.Version, func(in *event.VenueInput) error {
			change(in)
			return nil
		})
		if !errors.Is(err, event.ErrVenuePlaceLocked) {
			t.Errorf("%s with a confirmed event: got %v, want ErrVenuePlaceLocked", name, err)
		}
	}
	v := currentVenue(t, tree)
	renamed, err := tree.venues.Update(t.Context(), v.ID, v.Version, func(in *event.VenueInput) error {
		in.Name = "Zorlu PSM – Sponsor Stage"
		in.Description = new("Renamed for a sponsor.")
		return nil
	})
	if err != nil || renamed.Name != "Zorlu PSM – Sponsor Stage" {
		t.Errorf("rename with a confirmed event: got %+v, %v; want it renamed", renamed, err)
	}
}
