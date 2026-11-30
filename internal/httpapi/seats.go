package httpapi

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"uuid"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// seatHandler holds the handlers of the seat routes, like sectionHandler for sections. Seats are
// created a row at a time, many at once (POST /sections/{id}/seats), listed per section and
// deleted a row at a time (/sections/{id}/seats?row=A); a seat that exists is /seats/{id}.
type seatHandler struct {
	service *event.SeatService
	logger  *slog.Logger
}

// maxSeatRowsBodyBytes is the size limit of POST /sections/{id}/seats, larger than
// maxRequestBodyBytes: a request may create 2,000 seats, and given one by one (with types and
// view notes) they take up to about 200 bytes each. Rows given as ranges are much smaller.
const maxSeatRowsBodyBytes = 512 << 10

// seatID reads the :id part of a /seats/:id path. An id that isn't a UUID can't name a seat, so
// it is a 404, as for sections; seatID then writes that response and returns false.
func seatID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrSeatNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// createRows handles POST /api/v1/admin/sections/:id/seats: it creates the rows' seats, all or
// none, and answers 201 Created with them, in the section's order, as {"seats": [...]}. There is
// no Location header or ETag: the answer is many seats, each with its own version.
func (h seatHandler) createRows(c *gin.Context) {
	sectionID, ok := sectionID(c)
	if !ok {
		return
	}
	var req seatRowsRequest
	if !decodeJSONUpTo(c, maxSeatRowsBodyBytes, &req, jsonContentType) {
		return
	}

	seats, err := h.service.CreateRows(c.Request.Context(), sectionID, req.toInput())
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusCreated, toSeatListResponse(seats))
}

// list handles GET /api/v1/admin/sections/:id/seats: every seat of the section, row by row and
// seat by seat, as {"seats": [...]}. No paging: a seat map needs a section's seats at once.
func (h seatHandler) list(c *gin.Context) {
	sectionID, ok := sectionID(c)
	if !ok {
		return
	}
	seats, err := h.service.List(c.Request.Context(), sectionID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, toSeatListResponse(seats))
}

// deleteRow handles DELETE /api/v1/admin/sections/:id/seats?row=A: it deletes every seat of the
// row with this label (ignoring case) and answers 204 No Content. Like the bulk create, it needs
// no If-Match: it names a row, not one seat's version.
func (h seatHandler) deleteRow(c *gin.Context) {
	sectionID, ok := sectionID(c)
	if !ok {
		return
	}
	if _, err := h.service.DeleteRow(c.Request.Context(), sectionID, c.Query("row")); err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// get handles GET /api/v1/admin/seats/:id.
func (h seatHandler) get(c *gin.Context) {
	id, ok := seatID(c)
	if !ok {
		return
	}
	seat, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeSeat(c, http.StatusOK, seat)
}

// update handles PATCH /api/v1/admin/seats/:id, a JSON Merge Patch of the version named in
// If-Match, like PATCH /sections/:id.
func (h seatHandler) update(c *gin.Context) {
	id, ok := seatID(c)
	if !ok {
		return
	}
	version, ok := ifMatchVersion(c)
	if !ok {
		return
	}
	body, ok := readBody(c, mergePatchContentType, jsonContentType)
	if !ok {
		return
	}
	if !decodeStrict(c, body, &seatPatchShape{}) {
		return
	}
	var patch seatPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode seat patch: %w", err))
		return
	}
	if problems := patch.nulls(); len(problems) > 0 {
		writeValidationProblem(c, problems)
		return
	}

	seat, err := h.service.Update(c.Request.Context(), id, version, func(in *event.SeatInput) error {
		patch.apply(in)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeSeat(c, http.StatusOK, seat)
}

// delete handles DELETE /api/v1/admin/seats/:id of the version named in If-Match, and answers
// 204 No Content.
func (h seatHandler) delete(c *gin.Context) {
	id, ok := seatID(c)
	if !ok {
		return
	}
	version, ok := ifMatchVersion(c)
	if !ok {
		return
	}
	if err := h.service.Delete(c.Request.Context(), id, version); err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// writeSeat sends one seat with its version as the ETag.
func writeSeat(c *gin.Context, status int, seat event.Seat) {
	setETag(c, seat.Version)
	c.JSON(status, toSeatResponse(seat))
}

// seatRowsRequest is the JSON body of POST /sections/{id}/seats:
//
//	{"rows": [
//	  {"label": "A", "position": 1, "range": {"from": 1, "to": 20}, "aisle": [1, 20]},
//	  {"label": "B", "position": 2, "seats": [
//	    {"label": "1", "position": 1, "type": "wheelchair"},
//	    {"label": "4", "position": 4, "restricted_view": true, "view_note": "Pillar"}]}
//	]}
//
// A row has either a range (seats numbered from to to, all standard; aisle lists the seats next
// to an aisle) or its seats one by one. Two fields rather than one "seats" that is either an
// object or an array: each then has one type, which the strict decoding checks.
type seatRowsRequest struct {
	Rows []seatRowRequest `json:"rows"`
}

type seatRowRequest struct {
	Label    string            `json:"label"`
	Position int               `json:"position"`
	Range    *seatRangeRequest `json:"range"`
	Aisle    []int             `json:"aisle"`
	Seats    []rowSeatRequest  `json:"seats"`
}

type seatRangeRequest struct {
	From int `json:"from"`
	To   int `json:"to"`
}

type rowSeatRequest struct {
	Label          string         `json:"label"`
	Position       int            `json:"position"`
	Type           event.SeatType `json:"type"`
	RestrictedView bool           `json:"restricted_view"`
	ViewNote       *string        `json:"view_note"`
	Aisle          bool           `json:"aisle"`
}

func (r seatRowsRequest) toInput() []event.SeatRowInput {
	rows := make([]event.SeatRowInput, len(r.Rows))
	for i, row := range r.Rows {
		rows[i] = event.SeatRowInput{Label: row.Label, Position: row.Position, Aisle: row.Aisle}
		if row.Range != nil {
			rows[i].Range = &event.SeatRange{From: row.Range.From, To: row.Range.To}
		}
		for _, s := range row.Seats {
			rows[i].Seats = append(rows[i].Seats, event.RowSeatInput{
				Label: s.Label, Position: s.Position, Type: s.Type,
				RestrictedView: s.RestrictedView, ViewNote: s.ViewNote, Aisle: s.Aisle,
			})
		}
	}
	return rows
}

// seatPatchShape is the shape a PATCH /seats/{id} body is checked against: the fields that can
// change, with their types. A seat never moves to another section, so section_id is unknown.
type seatPatchShape struct {
	RowLabel       string         `json:"row_label"`
	SeatLabel      string         `json:"seat_label"`
	RowPosition    int            `json:"row_position"`
	SeatPosition   int            `json:"seat_position"`
	Type           event.SeatType `json:"type"`
	RestrictedView bool           `json:"restricted_view"`
	ViewNote       *string        `json:"view_note"`
	Aisle          bool           `json:"aisle"`
}

// seatPatch is the JSON body of PATCH /seats/{id}: any subset of the changeable fields, with the
// three states of patchField (left out, null, a value).
type seatPatch struct {
	RowLabel       patchField[string]         `json:"row_label"`
	SeatLabel      patchField[string]         `json:"seat_label"`
	RowPosition    patchField[int]            `json:"row_position"`
	SeatPosition   patchField[int]            `json:"seat_position"`
	Type           patchField[event.SeatType] `json:"type"`
	RestrictedView patchField[bool]           `json:"restricted_view"`
	ViewNote       patchField[string]         `json:"view_note"`
	Aisle          patchField[bool]           `json:"aisle"`
}

// nulls returns a problem for every field sent as null that can't be empty. Only view_note can
// be cleared; for the others null would be read as the zero value, and a seat's type or flags
// would then change silently (null "aisle" becoming false). Checked in the handler, before the
// service, like a missing coordinate of a venue's location.
func (p seatPatch) nulls() []event.FieldError {
	var problems []event.FieldError
	for _, f := range []struct {
		name string
		null bool
	}{
		{"row_label", p.RowLabel.Null},
		{"seat_label", p.SeatLabel.Null},
		{"row_position", p.RowPosition.Null},
		{"seat_position", p.SeatPosition.Null},
		{"type", p.Type.Null},
		{"restricted_view", p.RestrictedView.Null},
		{"aisle", p.Aisle.Null},
	} {
		if f.null {
			problems = append(problems, event.FieldError{Field: f.name, Message: "must not be null; leave it out to keep it"})
		}
	}
	return problems
}

// apply changes in, the seat's current values, by the patch; nulls was checked first, so only
// view_note can be null here, which clears it.
func (p seatPatch) apply(in *event.SeatInput) {
	setRequired(p.RowLabel, &in.RowLabel)
	setRequired(p.SeatLabel, &in.SeatLabel)
	setRequired(p.RowPosition, &in.RowPosition)
	setRequired(p.SeatPosition, &in.SeatPosition)
	setRequired(p.Type, &in.Type)
	setRequired(p.RestrictedView, &in.RestrictedView)
	setOptional(p.ViewNote, &in.ViewNote)
	setRequired(p.Aisle, &in.Aisle)
}

// seatResponse is the JSON form of a seat. view_note is null when there is none.
type seatResponse struct {
	ID             uuid.UUID      `json:"id"`
	SectionID      uuid.UUID      `json:"section_id"`
	RowLabel       string         `json:"row_label"`
	SeatLabel      string         `json:"seat_label"`
	RowPosition    int            `json:"row_position"`
	SeatPosition   int            `json:"seat_position"`
	Type           event.SeatType `json:"type"`
	RestrictedView bool           `json:"restricted_view"`
	ViewNote       *string        `json:"view_note"`
	Aisle          bool           `json:"aisle"`
	Version        int            `json:"version"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

func toSeatResponse(s event.Seat) seatResponse {
	return seatResponse{
		ID: s.ID, SectionID: s.SectionID, RowLabel: s.RowLabel, SeatLabel: s.SeatLabel,
		RowPosition: s.RowPosition, SeatPosition: s.SeatPosition, Type: s.Type,
		RestrictedView: s.RestrictedView, ViewNote: s.ViewNote, Aisle: s.Aisle, Version: s.Version,
		CreatedAt: s.CreatedAt.UTC(), UpdatedAt: s.UpdatedAt.UTC(),
	}
}

// seatListResponse is the JSON form of many seats: {"seats": [...]}.
type seatListResponse struct {
	Seats []seatResponse `json:"seats"`
}

func toSeatListResponse(seats []event.Seat) seatListResponse {
	resp := seatListResponse{Seats: make([]seatResponse, len(seats))} // [] when empty, not null
	for i, seat := range seats {
		resp.Seats[i] = toSeatResponse(seat)
	}
	return resp
}
