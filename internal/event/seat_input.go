package event

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// maxSeatLabelLength matches migration 5's CHECKs on row_label and seat_label.
	maxSeatLabelLength = 10
	// maxViewNoteLength matches migration 5's CHECK on view_note.
	maxViewNoteLength = 200
	// maxSeatPosition is the highest row or seat position, like maxSectionPosition: far more rows
	// and seats in a row than any section has, and small enough for the column.
	maxSeatPosition = 10000
	// maxSeatsPerRequest is how many seats one CreateRows may create. A large stadium block has
	// about 1,000 seats, so a section is created in one or two requests, while one request can't
	// make the server build and insert an unbounded number of rows.
	maxSeatsPerRequest = 2000
)

// SeatInput is every field of Seat an admin can change, the starting point of an update, like
// SectionInput. A new seat is described by a SeatRowInput instead, a row at a time.
type SeatInput struct {
	RowLabel       string
	SeatLabel      string
	RowPosition    int
	SeatPosition   int
	Type           SeatType // must be set: only a new seat's type defaults to SeatStandard
	RestrictedView bool
	ViewNote       *string
	Aisle          bool
}

// input returns the seat's changeable values, the starting point of an update, like
// Section.input.
func (s Seat) input() SeatInput {
	return SeatInput{
		RowLabel: s.RowLabel, SeatLabel: s.SeatLabel, RowPosition: s.RowPosition, SeatPosition: s.SeatPosition,
		Type: s.Type, RestrictedView: s.RestrictedView, ViewNote: s.ViewNote, Aisle: s.Aisle,
	}
}

// clean returns the seat as it will be stored, or a *ValidationError listing every broken rule.
// The limits match migration 5's CHECKs. Unlike a new seat's, a changed seat's type has no
// default: an update that empties it is refused, not silently made standard.
func (in SeatInput) clean() (SeatInput, error) {
	var problems fieldErrors
	in.RowLabel = problems.required("row_label", in.RowLabel, maxSeatLabelLength)
	in.SeatLabel = problems.required("seat_label", in.SeatLabel, maxSeatLabelLength)
	problems.position("row_position", in.RowPosition)
	problems.position("seat_position", in.SeatPosition)
	in.Type, in.ViewNote = problems.seatDetails("", in.Type, false, in.RestrictedView, in.ViewNote)
	if len(problems) > 0 {
		return SeatInput{}, &ValidationError{Fields: problems}
	}
	return in, nil
}

// SeatRowInput is one row of new seats: its label and position, and its seats, given in one of
// two ways (exactly one of Range and Seats):
//
//   - Range: seats numbered From to To, each labelled and positioned by its number ("1" at 1,
//     "2" at 2, ...), all standard; Aisle lists the seat positions next to an aisle.
//   - Seats: each seat on its own, for rows that a range can't describe: wheelchair spaces, a
//     restricted view, labels like "12A", gaps.
type SeatRowInput struct {
	Label    string
	Position int
	Range    *SeatRange
	Aisle    []int // with Range only
	Seats    []RowSeatInput
}

// SeatRange is the seat numbers From to To, both included.
type SeatRange struct {
	From, To int
}

// RowSeatInput is one seat of a SeatRowInput given seat by seat; the row's label and position
// are the row's.
type RowSeatInput struct {
	Label          string
	Position       int
	Type           SeatType // "" means SeatStandard
	RestrictedView bool
	ViewNote       *string
	Aisle          bool
}

// expandRows checks the rows and returns their seats, in the order given, or a *ValidationError
// listing every broken rule with its path in the request (e.g. "rows[1].seats[0].label"). Besides
// the rules of each seat, a request may create at most maxSeatsPerRequest seats, and no two of its
// seats may share a position or labels: the database would refuse it too, but then without
// saying which seats.
func expandRows(rows []SeatRowInput) ([]SeatInput, error) {
	var problems fieldErrors
	if len(rows) == 0 {
		problems.add("rows", "must have at least one row")
	}

	var seats []SeatInput
	var paths []string // the request path of each seat, for the duplicate checks below
	total := 0         // how many seats the rows describe, also those of a range too large to build
	for i, row := range rows {
		at := fmt.Sprintf("rows[%d]", i)
		label := problems.required(at+".label", row.Label, maxSeatLabelLength)
		problems.position(at+".position", row.Position)

		switch {
		case row.Range == nil && len(row.Seats) == 0:
			problems.add(at, "must have a range or seats")
		case row.Range != nil && len(row.Seats) > 0:
			problems.add(at, "must have a range or seats, not both")
		case row.Range != nil: // seats field empty (is equal to [])
			from, to := row.Range.From, row.Range.To
			problems.position(at+".range.from", from)
			problems.position(at+".range.to", to)
			if to < from {
				problems.add(at+".range.to", "must not be less than from")
			}
			aisle := map[int]bool{}
			for j, p := range row.Aisle {
				if p < from || p > to {
					problems.add(fmt.Sprintf("%s.aisle[%d]", at, j), "must be a seat of the range")
				}
				aisle[p] = true
			}
			// Only a valid range is counted (an invalid one is already a problem), so each adds at
			// most maxSeatPosition and the sum can't overflow. Its seats are generated only while
			// the request is within its limit, so a too-large request isn't built before it is
			// refused.
			valid := from >= 1 && to <= maxSeatPosition && from <= to
			if valid {
				total += to - from + 1
			}
			if valid && total <= maxSeatsPerRequest {
				for n := from; n <= to; n++ {
					seats = append(seats, SeatInput{
						RowLabel: label, SeatLabel: strconv.Itoa(n), RowPosition: row.Position, SeatPosition: n,
						Type: SeatStandard, Aisle: aisle[n],
					})
					paths = append(paths, fmt.Sprintf("%s.range (seat %d)", at, n))
				}
			}
		default: // Range field null.
			if row.Aisle != nil {
				problems.add(at+".aisle", "is only for a range; mark seats given one by one with their own aisle")
			}
			total += len(row.Seats)
			for j, seat := range row.Seats {
				sat := fmt.Sprintf("%s.seats[%d]", at, j)
				in := SeatInput{
					RowLabel:       label,
					SeatLabel:      problems.required(sat+".label", seat.Label, maxSeatLabelLength),
					RowPosition:    row.Position,
					SeatPosition:   seat.Position,
					RestrictedView: seat.RestrictedView,
					Aisle:          seat.Aisle,
				}
				problems.position(sat+".position", seat.Position)
				in.Type, in.ViewNote = problems.seatDetails(sat+".", seat.Type, true, seat.RestrictedView, seat.ViewNote)
				seats = append(seats, in)
				paths = append(paths, sat)
			}
		}
	}

	if total > maxSeatsPerRequest {
		problems.add("rows", fmt.Sprintf("must create at most %d seats at once; these rows have %d", maxSeatsPerRequest, total))
	}
	if len(problems) > 0 {
		return nil, &ValidationError{Fields: problems}
	}

	// Two seats of the request at one place, or with one pair of labels. Only checked once every
	// seat is valid, so each seat has a path.
	positions := map[[2]int]string{} // map that has a key type that is an int array with exactly two elements.
	labels := map[[2]string]string{}
	for i, s := range seats {
		pos := [2]int{s.RowPosition, s.SeatPosition}
		if first, ok := positions[pos]; ok {
			problems.add(paths[i], fmt.Sprintf("is at the same row and seat position as %s", first))
		} else {
			positions[pos] = paths[i]
		}
		lab := [2]string{strings.ToLower(s.RowLabel), strings.ToLower(s.SeatLabel)}
		if first, ok := labels[lab]; ok {
			problems.add(paths[i], fmt.Sprintf("has the same row and seat label as %s", first))
		} else {
			labels[lab] = paths[i]
		}
	}
	if len(problems) > 0 {
		return nil, &ValidationError{Fields: problems}
	}
	return seats, nil
}

// position checks a row or seat position: 1 to maxSeatPosition.
func (f *fieldErrors) position(field string, p int) {
	if p < 1 || p > maxSeatPosition {
		f.add(field, fmt.Sprintf("must be between 1 and %d", maxSeatPosition))
	}
}

// seatDetails checks a seat's type and view note, the fields prefix+"type" and prefix+"view_note",
// and returns them as stored: a blank note is none, and with defaultType no type means standard
// (a new seat; a changed one must keep a type). A note is only for a restricted view
// (seats_view_note_only_restricted).
func (f *fieldErrors) seatDetails(prefix string, typ SeatType, defaultType, restricted bool, note *string) (SeatType, *string) {
	switch {
	case typ == "" && defaultType:
		typ = SeatStandard
	case typ == SeatStandard, typ == SeatWheelchair, typ == SeatCompanion:
	default:
		f.add(prefix+"type", fmt.Sprintf("must be %s, %s or %s", SeatStandard, SeatWheelchair, SeatCompanion))
	}
	note = f.optional(prefix+"view_note", note, maxViewNoteLength)
	if note != nil && !restricted {
		f.add(prefix+"view_note", "must be left out unless restricted_view is true")
	}
	return typ, note
}
