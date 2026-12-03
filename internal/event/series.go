package event

import (
	"errors"
	"time"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// The series errors. httpapi turns ErrSeriesNotFound into 404 Not Found and the others into 409
// Conflict.
var (
	// ErrSeriesNotFound: no series has the requested id.
	ErrSeriesNotFound = errors.New("series not found")
	// ErrSeriesHasEvents: events are in the series, so it can't be deleted.
	ErrSeriesHasEvents = errors.New("series has events")
	// ErrSeriesHasPasses: passes belong to the series, so it can't be deleted.
	ErrSeriesHasPasses = errors.New("series has passes")
)

// Series groups events shown as one production: a film's showings, a team's home matches, the
// days of a festival. It is in no venue (a tour spans several) and has no status: an event points
// to its series, and the series itself holds only a name and a description. Names can repeat.
type Series struct {
	ID          uuid.UUID
	Name        string
	Description *string
	Version     int // as Venue.Version
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// toSeries converts a row of the event_series table into a Series, its times in UTC like toEvent.
func toSeries(row eventdb.EventSeries) Series {
	return Series{
		ID: row.ID, Name: row.Name, Description: row.Description, Version: int(row.Version),
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// SeriesInput is every field of a series an admin sets, like HallInput for halls.
type SeriesInput struct {
	Name        string
	Description *string
}

// input returns the series' changeable values, the starting point of an update, like Hall.input.
func (s Series) input() SeriesInput {
	return SeriesInput{Name: s.Name, Description: s.Description}
}

// clean returns the input as it will be stored, or a *ValidationError listing every broken rule,
// like HallInput.clean.
func (in SeriesInput) clean() (SeriesInput, error) {
	var problems fieldErrors
	in.Name = problems.required("name", in.Name, maxNameLength)
	in.Description = problems.optional("description", in.Description, maxDescriptionLength)
	if len(problems) > 0 {
		return SeriesInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}
