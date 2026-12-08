package event

import (
	"context"
	"errors"
	"fmt"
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
// it is a draft, announced or cancelled (an announced event is cancelled instead, M1 step 11).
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
// It locks only the event: the layout can't be deactivated or archived while the event holds it
// (submitted counts, see LayoutService.Deactivate and Archive), and the slot was taken by the
// submit.
func (s *EventService) Confirm(ctx context.Context, id uuid.UUID, version int) (Event, error) {
	var confirmed Event
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		row, err := lockForStep(ctx, q, id, toVersion(version), EventConfirm)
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
