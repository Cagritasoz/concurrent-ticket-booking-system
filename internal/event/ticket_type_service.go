package event

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// TicketTypeService holds the rules for ticket types, like TierService for tiers. It is safe for
// concurrent use; one instance serves every request.
//
// Ticket types change until their event is announced. Every change (Create, Update, Delete) locks
// the event first (FOR UPDATE, through lockTicketSetup) and then the type, the parent before the
// child, so the event can't be announced before the commit.
type TicketTypeService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewTicketTypeService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewTicketTypeService(pool *pgxpool.Pool) *TicketTypeService {
	return &TicketTypeService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the ticket type with this id, or ErrTicketTypeNotFound.
func (s *TicketTypeService) Get(ctx context.Context, id uuid.UUID) (TicketType, error) {
	row, err := s.queries.GetTicketType(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return TicketType{}, ErrTicketTypeNotFound
	}
	if err != nil {
		return TicketType{}, fmt.Errorf("get ticket type %s: %w", id, err)
	}
	return toTicketType(row), nil
}

// Create checks the input and stores it as a new ticket type of the event, without prices. It
// fails, storing nothing, with a *ValidationError, ErrEventNotFound, ErrTicketSetupLocked (the
// event is or was announced) or ErrTicketTypeNameTaken.
func (s *TicketTypeService) Create(ctx context.Context, eventID uuid.UUID, in TicketTypeInput) (TicketType, error) {
	in, err := in.clean()
	if err != nil {
		return TicketType{}, err
	}

	var created TicketType
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if _, err := lockTicketSetup(ctx, q, eventID); err != nil {
			return err
		}
		row, err := q.CreateTicketType(ctx, eventdb.CreateTicketTypeParams{
			EventID: eventID, Name: in.Name, Description: in.Description, Visibility: string(in.Visibility),
		})
		if postgres.IsUniqueViolation(err, "ticket_types_event_id_name_key") {
			return ErrTicketTypeNameTaken // the unique index is the real check, as for tiers
		}
		if err != nil {
			return fmt.Errorf("create ticket type of event %s: %w", eventID, err)
		}
		created = toTicketType(row)
		return nil
	})
	if err != nil {
		return TicketType{}, err
	}
	return created, nil
}

// List returns every ticket type of the event, admin-only ones included, in the order they were
// created. There is no paging: an event has only a few types. An unknown event is
// ErrEventNotFound.
func (s *TicketTypeService) List(ctx context.Context, eventID uuid.UUID) ([]TicketType, error) {
	// As in TierService.List: the event is read first to tell "no types" from "no such event".
	if _, err := s.queries.GetEvent(ctx, eventID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrEventNotFound
	} else if err != nil {
		return nil, fmt.Errorf("get event %s: %w", eventID, err)
	}

	rows, err := s.queries.ListTicketTypes(ctx, eventID)
	if err != nil {
		return nil, fmt.Errorf("list ticket types of event %s: %w", eventID, err)
	}
	types := make([]TicketType, len(rows)) // [] in JSON when there are none, not null
	for i, row := range rows {
		types[i] = toTicketType(row)
	}
	return types, nil
}

// Update changes the ticket type with this id and returns it as stored, like TierService.Update:
// change gets the type's current values while the row is locked, and the result is checked with
// the rules of Create. It fails, storing nothing, with ErrTicketTypeNotFound,
// ErrTicketSetupLocked, ErrVersionMismatch, an error from change, a *ValidationError or
// ErrTicketTypeNameTaken.
func (s *TicketTypeService) Update(ctx context.Context, id uuid.UUID, version int,
	change func(in *TicketTypeInput) error) (TicketType, error) {
	var updated TicketType
	err := s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.TicketType) error {
		in := toTicketType(row).input()
		if err := change(&in); err != nil {
			return err
		}
		in, err := in.clean()
		if err != nil {
			return err
		}
		stored, err := q.UpdateTicketType(ctx, eventdb.UpdateTicketTypeParams{
			ID: id, Version: row.Version, Name: in.Name, Description: in.Description,
			Visibility: string(in.Visibility),
		})
		if postgres.IsUniqueViolation(err, "ticket_types_event_id_name_key") {
			return ErrTicketTypeNameTaken
		}
		if err != nil {
			return fmt.Errorf("update ticket type %s: %w", id, err)
		}
		updated = toTicketType(stored)
		return nil
	})
	if err != nil {
		return TicketType{}, err
	}
	return updated, nil
}

// Delete removes the ticket type with this id and its prices. It fails with
// ErrTicketTypeNotFound, ErrTicketSetupLocked or ErrVersionMismatch.
func (s *TicketTypeService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	return s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.TicketType) error {
		if _, err := q.DeleteTicketType(ctx, eventdb.DeleteTicketTypeParams{ID: id, Version: row.Version}); err != nil {
			return fmt.Errorf("delete ticket type %s: %w", id, err)
		}
		return nil // exactly one row: the type is locked and its version was just checked
	})
}

// change runs the checks Update and Delete share, in one transaction, and then fn, in the order
// of TierService.change: read the type to learn its event, lock the event and check it isn't
// announced, lock the type and read it again, check the version.
func (s *TicketTypeService) change(ctx context.Context, id uuid.UUID, version int,
	fn func(q *eventdb.Queries, row eventdb.TicketType) error) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetTicketType(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTicketTypeNotFound
		}
		if err != nil {
			return fmt.Errorf("get ticket type %s: %w", id, err)
		}
		if _, err := lockTicketSetup(ctx, q, row.EventID); errors.Is(err, ErrEventNotFound) {
			return ErrTicketTypeNotFound // the event was deleted after the read above, and the type with it
		} else if err != nil {
			return err
		}

		row, err = q.GetTicketTypeForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTicketTypeNotFound // deleted between the first read and the lock
		}
		if err != nil {
			return fmt.Errorf("lock ticket type %s: %w", id, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		return fn(q, row)
	})
}
