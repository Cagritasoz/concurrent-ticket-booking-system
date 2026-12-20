package event

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// The lifecycle's errors (besides *TransitionError). httpapi turns them into 409 Conflict.
var (
	// ErrHallSlotTaken: another event of the hall already holds an overlapping time (submitted,
	// confirmed or announced), so this one can't be submitted for it.
	ErrHallSlotTaken = errors.New("another event holds the hall at this time")
	// ErrEventStarted: the event's start has passed, so the venue can't be asked for it.
	ErrEventStarted = errors.New("event has started")
	// ErrEventEnded: the event is over, so it took place and can't be cancelled.
	ErrEventEnded = errors.New("event has ended")
)

// Submit sends a draft event to the venue, asking for its date and layout, and returns it as
// stored: submitted, holding the hall's time slot. It fails, storing nothing, with
// ErrEventNotFound, ErrVersionMismatch, a *TransitionError if it isn't a draft, ErrVenueArchived,
// ErrHallArchived, ErrLayoutArchived or ErrLayoutNotActive if its layout or what it is in isn't
// active, ErrEventStarted, or ErrHallSlotTaken.
//
// Locks, in the order Create and Update use: the venue, hall and layout with shared locks
// (lockActiveLayout), so the layout can't be deactivated or archived before the commit; then the
// event FOR UPDATE. The event is read once before, without a lock, only to learn its layout. A
// draft moved to another layout in between has a new version, and versions only grow, so the
// version check under the lock catches it (412) instead of trusting the wrong layout. The slot itself is decided by the update (see
// SubmitEvent): two submits for one slot can't both get it.
func (s *EventService) Submit(ctx context.Context, id uuid.UUID, version int) (Event, error) {
	expected := toVersion(version)
	var submitted Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetEvent(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEventNotFound
		}
		if err != nil {
			return fmt.Errorf("get event %s: %w", id, err)
		}
		if _, err := lockActiveLayout(ctx, q, row.LayoutID); err != nil {
			return err
		}
		row, err = lockForStep(ctx, q, id, expected, EventSubmit)
		if err != nil {
			return err
		}
		if !row.StartsAt.After(s.now()) {
			return ErrEventStarted
		}

		stored, err := q.SubmitEvent(ctx, eventdb.SubmitEventParams{ID: id, Version: row.Version})
		if postgres.IsExclusionViolation(err, "events_no_overlap_in_hall") {
			return ErrHallSlotTaken
		}
		if err != nil {
			return fmt.Errorf("submit event %s: %w", id, err)
		}
		submitted = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return submitted, nil
}

// Withdraw takes a submitted or confirmed event back to draft, at the organizer's request, and
// returns it as stored: it frees the hall's time slot, and can be changed and submitted again.
// It fails, storing nothing, with ErrEventNotFound, ErrVersionMismatch, or a *TransitionError if
// it is a draft, announced or cancelled (an announced event is cancelled instead).
func (s *EventService) Withdraw(ctx context.Context, id uuid.UUID, version int) (Event, error) {
	var withdrawn Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := lockForStep(ctx, q, id, toVersion(version), EventWithdraw)
		if err != nil {
			return err
		}
		stored, err := q.WithdrawEvent(ctx, eventdb.WithdrawEventParams{ID: id, Version: row.Version})
		if err != nil {
			return fmt.Errorf("withdraw event %s: %w", id, err)
		}
		withdrawn = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return withdrawn, nil
}

// maxDeclineReasonLength is the longest decline reason, as the table's CHECK allows.
const maxDeclineReasonLength = 2000

// Confirm is the venue agreeing to a submitted event's date and layout, and returns the event as
// stored: confirmed, and its layout frozen from now on. It fails, storing nothing, with
// ErrEventNotFound, ErrVersionMismatch, a *TransitionError if it isn't submitted, or
// ErrEventStarted: a date that has passed can't be agreed to.
//
// It locks the venue FOR SHARE and then the event: a confirmed event fixes the venue's place,
// so a move of the venue must wait for the confirm, or the confirm for the move (see
// VenueService.Update). Nothing else above the event: the layout can't be deactivated or archived
// while the event holds it (submitted counts, see LayoutService.Deactivate and Archive), and the
// slot was taken by the submit.
func (s *EventService) Confirm(ctx context.Context, id uuid.UUID, version int) (Event, error) {
	var confirmed Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := q.GetEvent(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEventNotFound
		}
		if err != nil {
			return fmt.Errorf("get event %s: %w", id, err)
		}
		// A confirmed event fixes its venue's place (address, location, time zone), which
		// VenueService.Update checks with the venue locked FOR UPDATE. Holding the venue FOR SHARE
		// until the commit means a move and a confirm can't pass each other: whichever comes
		// second waits, and a move then sees the confirmed event.
		if err := lockVenueOf(ctx, q, row.HallID); err != nil {
			return err
		}
		row, err = lockForStep(ctx, q, id, toVersion(version), EventConfirm)
		if err != nil {
			return err
		}
		if !row.StartsAt.After(s.now()) {
			return ErrEventStarted
		}
		stored, err := q.ConfirmEvent(ctx, eventdb.ConfirmEventParams{ID: id, Version: row.Version})
		if err != nil {
			return fmt.Errorf("confirm event %s: %w", id, err)
		}
		confirmed = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return confirmed, nil
}

// Decline is the venue saying no to a submitted event, with a reason for the organizer (e.g. "The
// hall is booked for maintenance"), and returns the event as stored: a draft again, with the
// reason, its slot freed. It fails, storing nothing, with a *ValidationError on reason (required,
// at most 2000 characters, trimmed), ErrEventNotFound, ErrVersionMismatch, or a *TransitionError
// if it isn't submitted (a confirmed event is withdrawn by its organizer instead).
func (s *EventService) Decline(ctx context.Context, id uuid.UUID, version int, reason string) (Event, error) {
	var problems fieldErrors
	reason = problems.required("reason", reason, maxDeclineReasonLength)
	if len(problems) > 0 {
		return Event{}, &ValidationError{Fields: problems}
	}

	var declined Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := lockForStep(ctx, q, id, toVersion(version), EventDecline)
		if err != nil {
			return err
		}
		stored, err := q.DeclineEvent(ctx, eventdb.DeclineEventParams{ID: id, Version: row.Version, DeclineReason: &reason})
		if err != nil {
			return fmt.Errorf("decline event %s: %w", id, err)
		}
		declined = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return declined, nil
}

// AnnounceError is why a confirmed event isn't ready to be announced, every problem at once, so
// the organizer can fix them all before trying again. httpapi turns it into 409 Conflict.
type AnnounceError struct {
	// NoTickets is set when the event has no tickets at all: none of its tiers (if any) has seats or
	// places, so it would have nothing to sell. EmptyTiers is then left out, as it would only repeat it.
	NoTickets bool
	// EmptyTiers are tiers without tickets (no seats or places), when the event has some elsewhere.
	EmptyTiers []string
	// UnpricedTiers are tiers sold as single tickets (single or shared) without a price.
	UnpricedTiers []string
	// UnusedPassOnlyTiers are pass_only tiers no pass takes tickets from.
	UnusedPassOnlyTiers []string
	// OverfullSections are standing sections with more tickets than their capacity.
	OverfullSections []OverfullSection
	// HallOverCapacity is set when all the event's tickets together are more than the hall holds.
	HallOverCapacity *Overfull
}

// Overfull is a capacity and the tickets that are over it.
type Overfull struct {
	Capacity int
	Tickets  int
}

// OverfullSection is a standing section with more tickets than its capacity.
type OverfullSection struct {
	Name string
	Overfull
}

// Problems returns each problem as a sentence, in a fixed order.
func (e *AnnounceError) Problems() []string {
	var problems []string
	if e.NoTickets {
		problems = append(problems, "no tickets: give its tiers seats or places")
	}
	if len(e.EmptyTiers) > 0 {
		problems = append(problems, "tiers without tickets: "+strings.Join(e.EmptyTiers, ", "))
	}
	if len(e.UnpricedTiers) > 0 {
		problems = append(problems, "tiers without a price: "+strings.Join(e.UnpricedTiers, ", "))
	}
	if len(e.UnusedPassOnlyTiers) > 0 {
		problems = append(problems, "pass_only tiers no pass uses: "+strings.Join(e.UnusedPassOnlyTiers, ", "))
	}
	for _, s := range e.OverfullSections {
		problems = append(problems, fmt.Sprintf("%s holds %d but has %d tickets", s.Name, s.Capacity, s.Tickets))
	}
	if h := e.HallOverCapacity; h != nil {
		problems = append(problems, fmt.Sprintf("the hall holds %d but the event has %d tickets", h.Capacity, h.Tickets))
	}
	return problems
}

func (e *AnnounceError) Error() string {
	return "event isn't ready to announce: " + strings.Join(e.Problems(), "; ")
}

// Announce makes a confirmed event public and returns it as stored: announced, its tickets for
// sale between on_sale_at and off_sale_at (bookings come in M3). It fails, storing nothing, with
// ErrEventNotFound, ErrVersionMismatch, a *TransitionError if it isn't confirmed, ErrVenueArchived,
// ErrHallArchived, ErrLayoutArchived or ErrLayoutNotActive (which a confirmed event's layout
// shouldn't be: this checks it rather than assumes it), ErrEventStarted, or an *AnnounceError
// listing every reason it isn't ready:
//
//   - the event has tickets, and every tier has some, so there is something to buy in each;
//   - every tier sold as single tickets has a price, and every pass_only tier is used by a pass,
//     so every ticket can be sold one way or the other;
//   - each standing section's tickets fit its capacity, and all the tickets fit the hall's
//     capacity (when the hall has one).
//
// Locks, as for Submit: the layout's tree with shared locks, then the event FOR UPDATE. Tiers,
// prices and tickets only change with the event locked FOR UPDATE (and not at all once it is
// announced), the sections can't change while the layout is active and locked, and the hall's
// capacity can't while the hall is locked; so the checks hold at the commit. Two of them only hold
// at that moment: a draft pass can still drop a pass_only tier afterwards, and the hall's capacity
// can still be lowered. What may change after announcing is M1 step 11's (the edit rules).
func (s *EventService) Announce(ctx context.Context, id uuid.UUID, version int) (Event, error) {
	expected := toVersion(version)
	var announced Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetEvent(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEventNotFound
		}
		if err != nil {
			return fmt.Errorf("get event %s: %w", id, err)
		}
		layout, err := lockActiveLayout(ctx, q, row.LayoutID)
		if err != nil {
			return err
		}
		row, err = lockForStep(ctx, q, id, expected, EventAnnounce)
		if err != nil {
			return err
		}
		if !row.StartsAt.After(s.now()) {
			return ErrEventStarted
		}
		if err := checkReadyToAnnounce(ctx, q, id, layout.HallID); err != nil {
			return err
		}

		stored, err := q.AnnounceEvent(ctx, eventdb.AnnounceEventParams{ID: id, Version: row.Version})
		if err != nil {
			return fmt.Errorf("announce event %s: %w", id, err)
		}
		announced = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return announced, nil
}

// checkReadyToAnnounce runs every check of Announce and returns an *AnnounceError with all that
// failed, or nil. Run it with the event and its layout's tree locked (see Announce).
func checkReadyToAnnounce(ctx context.Context, q *eventdb.Queries, id, hallID uuid.UUID) error {
	var problems AnnounceError
	tickets, err := q.CountEventTickets(ctx, id)
	if err != nil {
		return fmt.Errorf("count tickets of event %s: %w", id, err)
	}
	if tickets == 0 {
		problems.NoTickets = true
	} else if problems.EmptyTiers, err = q.ListEmptyTiers(ctx, id); err != nil {
		return fmt.Errorf("check tickets of the tiers of event %s: %w", id, err)
	}
	if problems.UnpricedTiers, err = q.ListUnpricedTiers(ctx, id); err != nil {
		return fmt.Errorf("check prices of event %s: %w", id, err)
	}
	if problems.UnusedPassOnlyTiers, err = q.ListUnusedPassOnlyTiers(ctx, id); err != nil {
		return fmt.Errorf("check pass_only tiers of event %s: %w", id, err)
	}
	overfull, err := q.ListOverfullSections(ctx, id)
	if err != nil {
		return fmt.Errorf("check sections of event %s: %w", id, err)
	}
	for _, s := range overfull {
		// A standing section always has a capacity (sections_capacity_only_standing).
		problems.OverfullSections = append(problems.OverfullSections,
			OverfullSection{Name: s.Name, Overfull: Overfull{Capacity: int(*s.Capacity), Tickets: int(s.Tickets)}})
	}

	hall, err := q.GetHall(ctx, hallID) // locked FOR SHARE by lockActiveLayout
	if err != nil {
		return fmt.Errorf("get hall %s: %w", hallID, err)
	}
	if hall.Capacity != nil && tickets > int64(*hall.Capacity) {
		problems.HallOverCapacity = &Overfull{Capacity: int(*hall.Capacity), Tickets: int(tickets)}
	}

	if len(problems.Problems()) > 0 {
		return &problems
	}
	return nil
}

// EventTimes are the times a reschedule can change: the show, the doors, the hall's reservation
// and the sales window. Nothing else about an announced event changes with them.
type EventTimes struct {
	StartsAt          time.Time
	EndsAt            time.Time
	DoorsOpenAt       *time.Time
	HallReservedFrom  *time.Time
	HallReservedUntil *time.Time
	OnSaleAt          *time.Time
	OffSaleAt         *time.Time
}

// times returns the event's times.
func (e Event) times() EventTimes {
	return EventTimes{StartsAt: e.StartsAt, EndsAt: e.EndsAt, DoorsOpenAt: e.DoorsOpenAt,
		HallReservedFrom: e.HallReservedFrom, HallReservedUntil: e.HallReservedUntil,
		OnSaleAt: e.OnSaleAt, OffSaleAt: e.OffSaleAt}
}

// withTimes returns the input with the times replaced.
func (in EventInput) withTimes(t EventTimes) EventInput {
	in.StartsAt, in.EndsAt, in.DoorsOpenAt = t.StartsAt, t.EndsAt, t.DoorsOpenAt
	in.HallReservedFrom, in.HallReservedUntil = t.HallReservedFrom, t.HallReservedUntil
	in.OnSaleAt, in.OffSaleAt = t.OnSaleAt, t.OffSaleAt
	return in
}

// times returns the input's times.
func (in EventInput) times() EventTimes {
	return EventTimes{StartsAt: in.StartsAt, EndsAt: in.EndsAt, DoorsOpenAt: in.DoorsOpenAt,
		HallReservedFrom: in.HallReservedFrom, HallReservedUntil: in.HallReservedUntil,
		OnSaleAt: in.OnSaleAt, OffSaleAt: in.OffSaleAt}
}

// sameTime reports whether two optional times are the same instant (nil is no time).
func sameTime(x, y *time.Time) bool {
	return x == nil && y == nil || x != nil && y != nil && x.Equal(*y)
}

// sameTimes reports whether two sets of times are the same instants.
func sameTimes(a, b EventTimes) bool {
	return a.StartsAt.Equal(b.StartsAt) && a.EndsAt.Equal(b.EndsAt) && sameTime(a.DoorsOpenAt, b.DoorsOpenAt) &&
		sameTime(a.HallReservedFrom, b.HallReservedFrom) && sameTime(a.HallReservedUntil, b.HallReservedUntil) &&
		sameTime(a.OnSaleAt, b.OnSaleAt) && sameTime(a.OffSaleAt, b.OffSaleAt)
}

// Reschedule changes the times of an announced event and returns it as stored: still announced,
// with rescheduled_at set, its tickets valid for the new date. change gets the current times while
// the event is locked, like Update. The new times are checked as a draft's are (cleaned, each
// problem a *ValidationError field), and the new start must be in the future. Times that don't
// change anything store nothing and return the event as it is.
//
// Sales that have opened (on_sale_at passed, or none, meaning at the announcement) can't be moved:
// customers can already buy, so on_sale_at can't change then (a *ValidationError on it).
// off_sale_at can always change, so sales can close in line with the new date.
//
// It fails, storing nothing, with ErrEventNotFound, ErrVersionMismatch, a *TransitionError if it
// isn't announced, ErrEventStarted, an error from change, a *ValidationError, or ErrHallSlotTaken
// if another event of the hall holds the new time. Only the event is locked: the update itself is
// checked against the hall's other events, as for Submit.
func (s *EventService) Reschedule(ctx context.Context, id uuid.UUID, version int, change func(t *EventTimes) error) (Event, error) {
	var rescheduled Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := lockForStep(ctx, q, id, toVersion(version), EventReschedule)
		if err != nil {
			return err
		}
		now := s.now()
		if !row.StartsAt.After(now) {
			return ErrEventStarted
		}

		current := toEvent(row)
		times := current.times()
		if err := change(&times); err != nil {
			return err
		}
		in, err := current.input().withTimes(times).clean(now, true)
		if err != nil {
			return err
		}
		salesOpened := current.OnSaleAt == nil || !current.OnSaleAt.After(now)
		if salesOpened && !sameTime(in.OnSaleAt, current.OnSaleAt) {
			return fieldError("on_sale_at", "sales have opened: it can't change")
		}
		if sameTimes(in.times(), current.times()) {
			rescheduled = current // nothing to change
			return nil
		}

		stored, err := q.RescheduleEvent(ctx, eventdb.RescheduleEventParams{
			ID: id, Version: row.Version, StartsAt: in.StartsAt, EndsAt: in.EndsAt, DoorsOpenAt: in.DoorsOpenAt,
			HallReservedFrom: in.HallReservedFrom, HallReservedUntil: in.HallReservedUntil,
			OnSaleAt: in.OnSaleAt, OffSaleAt: in.OffSaleAt,
		})
		if postgres.IsExclusionViolation(err, "events_no_overlap_in_hall") {
			return ErrHallSlotTaken
		}
		if err != nil {
			return fmt.Errorf("reschedule event %s: %w", id, err)
		}
		rescheduled = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return rescheduled, nil
}

// Cancel calls off an announced event and returns it as stored: cancelled, for good, with its
// hall's time slot freed. Its tickets stay, as history: from M3 a cancelled event sells nothing,
// and its bookings are refunded in M7. It fails, storing nothing, with ErrEventNotFound,
// ErrVersionMismatch, a *TransitionError if it isn't announced (one that isn't announced yet is
// withdrawn or deleted instead), or ErrEventEnded once its end has passed: it took place. An
// event that has started but not ended can be cancelled, e.g. a show stopped halfway.
//
// It locks only the event: nothing above it depends on the cancel. The rules that count events
// past the draft stage (a frozen layout, the venue's place) count a cancelled event as they
// counted it announced, and the slot is freed by the update itself.
func (s *EventService) Cancel(ctx context.Context, id uuid.UUID, version int) (Event, error) {
	var cancelled Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := lockForStep(ctx, q, id, toVersion(version), EventCancel)
		if err != nil {
			return err
		}
		if !row.EndsAt.After(s.now()) {
			return ErrEventEnded
		}
		stored, err := q.CancelEvent(ctx, eventdb.CancelEventParams{ID: id, Version: row.Version})
		if err != nil {
			return fmt.Errorf("cancel event %s: %w", id, err)
		}
		cancelled = toEvent(stored)
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	return cancelled, nil
}

// lockVenueOf locks the venue of the hall FOR SHARE, until the transaction ends. Unlike lockHall
// it checks nothing: the caller only needs the venue's place to stay as it is. A hall with events
// can't be deleted (their foreign key), so both rows exist for an event's hall.
func lockVenueOf(ctx context.Context, q *eventdb.Queries, hallID uuid.UUID) error {
	hall, err := q.GetHall(ctx, hallID)
	if err != nil {
		return fmt.Errorf("get hall %s: %w", hallID, err)
	}
	if _, err := q.GetVenueForShare(ctx, hall.VenueID); err != nil {
		return fmt.Errorf("lock venue %s: %w", hall.VenueID, err)
	}
	return nil
}

// lockForStep locks the event (FOR UPDATE) in the transaction of q and checks the step is allowed
// (checkStep), so the step's compare-and-set query then updates exactly this row. It fails with
// ErrEventNotFound, ErrVersionMismatch or a *TransitionError.
func lockForStep(ctx context.Context, q *eventdb.Queries, id uuid.UUID, expected int32, action EventAction) (eventdb.Event, error) {
	row, err := q.GetEventForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventdb.Event{}, ErrEventNotFound
	}
	if err != nil {
		return eventdb.Event{}, fmt.Errorf("lock event %s: %w", id, err)
	}
	if err := checkStep(row, expected, action); err != nil {
		return eventdb.Event{}, err
	}
	return row, nil
}

// checkStep returns ErrVersionMismatch if the event has another version, or a *TransitionError
// if its status doesn't allow the action. The version comes first, as everywhere: a caller who
// missed a change should read the event again before being told about its status.
func checkStep(row eventdb.Event, expected int32, action EventAction) error {
	if row.Version != expected {
		return ErrVersionMismatch
	}
	_, err := nextStatus(EventStatus(row.Status), action)
	return err
}
