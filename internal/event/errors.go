package event

import (
	"errors"
	"math"
)

// ErrVersionMismatch is returned when a change names a version that is no longer the current
// one: someone else changed the object since the caller read it. The caller should read it again
// and redo its change on the new values. It is optimistic locking, like JPA's @Version and its
// OptimisticLockException; httpapi turns it into 412 Precondition Failed. Every versioned object
// of this module (venues now; halls, layouts and the rest as they are built) returns this one
// error, so httpapi needs one rule for all of them.
var ErrVersionMismatch = errors.New("version mismatch: changed since it was read")

// The errors events bring to the venue tree, shared by venues, halls and layouts like
// ErrVersionMismatch. httpapi turns both into 409 Conflict.
var (
	// ErrHasUpcomingEvents: archiving is refused while an upcoming event (submitted, confirmed or
	// announced, and not yet over) is held there: it must take place or be cancelled first. Past
	// and cancelled events don't block it, since archiving keeps their history.
	ErrHasUpcomingEvents = errors.New("has upcoming events")
	// ErrUsedByEvents: deleting is refused while any event, a draft too, is in it (the events'
	// foreign key has no ON DELETE): archive it instead, or delete the drafts first.
	ErrUsedByEvents = errors.New("used by events")
)

// toVersion converts a version a caller passed into the column's type, a Postgres integer
// (int32). Versions start at 1, so a value outside 1..MaxInt32 can't be the current version of
// anything; it becomes 0, which no row has, and the query's normal "no match" handling reports
// the mismatch (or a 404 for an unknown id).
func toVersion(version int) int32 {
	if version < 1 || version > math.MaxInt32 {
		return 0
	}
	return int32(version)
}
