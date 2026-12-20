package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"uuid"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// eventHandler holds the handlers of the event routes. Events aren't nested under their layout:
// an event is looked for by date and status across venues more than within one layout, and its
// layout can change while it is a draft, so it lives at /events and names its layout in the body.
type eventHandler struct {
	service *event.EventService
	logger  *slog.Logger
}

// eventsPath is where events live; the Location of a new event points into it.
const eventsPath = "/api/v1/admin/events"

// eventID reads the :id part of an /events/:id path. An id that isn't a UUID can't name an event,
// so it is a 404; eventID then writes that response and returns false.
func eventID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrEventNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// writeEvent sends one event with its version as the ETag.
func writeEvent(c *gin.Context, status int, e event.Event) {
	setETag(c, e.Version)
	c.JSON(status, toEventResponse(e))
}

// create handles POST /api/v1/admin/events. It answers 201 Created with the new draft, its ETag
// and its URL in the Location header.
func (h eventHandler) create(c *gin.Context) {
	var req eventRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	in, problems := req.toInput()
	if len(problems) > 0 {
		writeValidationProblem(c, problems)
		return
	}
	e, err := h.service.Create(c.Request.Context(), in)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", eventsPath+"/"+e.ID.String())
	writeEvent(c, http.StatusCreated, e)
}

// list handles GET /api/v1/admin/events?status=announced&limit=20&cursor=..., one page of events
// by start time, like GET /venues: every parameter is optional, status defaults to announced (the
// public ones, as active is for venues; ?status=draft lists the ones being prepared), and the
// next page is asked for with the next_cursor of the previous one.
func (h eventHandler) list(c *gin.Context) {
	status := event.EventAnnounced
	if s := c.Query("status"); s != "" {
		status = event.EventStatus(s) // the service checks it is one of the statuses
	}
	after, limit, ok := pageParams(c, event.DefaultEventPageSize, event.MaxEventPageSize, decodeEventCursor)
	if !ok {
		return
	}

	page, err := h.service.List(c.Request.Context(), status, after, limit)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, toEventListResponse(page))
}

// get handles GET /api/v1/admin/events/:id, events of every status.
func (h eventHandler) get(c *gin.Context) {
	id, ok := eventID(c)
	if !ok {
		return
	}
	e, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeEvent(c, http.StatusOK, e)
}

// update handles PATCH /api/v1/admin/events/:id, a JSON Merge Patch of a draft at the version
// named in If-Match, like PATCH /layouts/:id. null clears the optional fields; for the required
// ones (layout_id, name, starts_at, ends_at, currency) it empties them, which the service reports.
func (h eventHandler) update(c *gin.Context) {
	id, ok := eventID(c)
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
	if !decodeStrict(c, body, &eventRequest{}) {
		return
	}
	var patch eventPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode event patch: %w", err))
		return
	}
	times, problems := patch.times()
	if len(problems) > 0 {
		writeValidationProblem(c, problems)
		return
	}

	e, err := h.service.Update(c.Request.Context(), id, version, func(in *event.EventInput) error {
		patch.apply(in, times)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeEvent(c, http.StatusOK, e)
}

// submit handles POST /api/v1/admin/events/:id/submit of the version named in If-Match: a draft
// is sent to the venue and takes the hall's time slot.
func (h eventHandler) submit(c *gin.Context) {
	h.step(c, h.service.Submit)
}

// announce handles POST /api/v1/admin/events/:id/announce of the version named in If-Match: a
// confirmed event that passes every check becomes public.
func (h eventHandler) announce(c *gin.Context) {
	h.step(c, h.service.Announce)
}

// rescheduleRequest is the shape of POST /events/{id}/reschedule's body: a JSON Merge Patch of
// the event's times only. decodeStrict checks the body against it, so any other field (the name,
// the layout, the currency) is a 400: an announced event changes nothing else this way.
type rescheduleRequest struct {
	StartsAt          *string `json:"starts_at"`
	EndsAt            *string `json:"ends_at"`
	DoorsOpenAt       *string `json:"doors_open_at"`
	HallReservedFrom  *string `json:"hall_reserved_from"`
	HallReservedUntil *string `json:"hall_reserved_until"`
	OnSaleAt          *string `json:"on_sale_at"`
	OffSaleAt         *string `json:"off_sale_at"`
}

// reschedule handles POST /api/v1/admin/events/:id/reschedule of the version named in If-Match:
// an announced event gets new times (only those sent change; null clears an optional one) and
// stays announced.
func (h eventHandler) reschedule(c *gin.Context) {
	id, ok := eventID(c)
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
	if !decodeStrict(c, body, &rescheduleRequest{}) {
		return
	}
	var patch eventPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode reschedule: %w", err))
		return
	}
	times, problems := patch.times()
	if len(problems) > 0 {
		writeValidationProblem(c, problems)
		return
	}

	e, err := h.service.Reschedule(c.Request.Context(), id, version, func(t *event.EventTimes) error {
		times.apply(t)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeEvent(c, http.StatusOK, e)
}

// cancel handles POST /api/v1/admin/events/:id/cancel of the version named in If-Match: an
// announced event that hasn't ended is called off, for good, and frees the slot.
func (h eventHandler) cancel(c *gin.Context) {
	h.step(c, h.service.Cancel)
}

// withdraw handles POST /api/v1/admin/events/:id/withdraw of the version named in If-Match: a
// submitted or confirmed event goes back to draft and frees the slot.
func (h eventHandler) withdraw(c *gin.Context) {
	h.step(c, h.service.Withdraw)
}

// confirm handles POST /api/v1/admin/events/:id/confirm of the version named in If-Match: the
// venue agrees to a submitted event, whose layout is frozen from then on.
func (h eventHandler) confirm(c *gin.Context) {
	h.step(c, h.service.Confirm)
}

// declineRequest is the JSON body of POST /events/{id}/decline.
type declineRequest struct {
	Reason string `json:"reason"`
}

// decline handles POST /api/v1/admin/events/:id/decline of the version named in If-Match, with
// a body {"reason": "..."}: the venue says no to a submitted event, which goes back to draft with
// the reason. A missing or empty reason is a 400 from the service.
func (h eventHandler) decline(c *gin.Context) {
	id, ok := eventID(c)
	if !ok {
		return
	}
	version, ok := ifMatchVersion(c)
	if !ok {
		return
	}
	body, ok := readBody(c, jsonContentType)
	if !ok {
		return
	}
	var req declineRequest
	if !decodeStrict(c, body, &req) {
		return
	}
	e, err := h.service.Decline(c.Request.Context(), id, version, req.Reason)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeEvent(c, http.StatusOK, e)
}

// step is the shared body of the lifecycle's requests without a body, like
// layoutHandler.changeStatus: it answers 200 with the event as stored and its new ETag.
func (h eventHandler) step(c *gin.Context, op func(context.Context, uuid.UUID, int) (event.Event, error)) {
	id, ok := eventID(c)
	if !ok {
		return
	}
	version, ok := ifMatchVersion(c)
	if !ok {
		return
	}
	e, err := op(c.Request.Context(), id, version)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeEvent(c, http.StatusOK, e)
}

// delete handles DELETE /api/v1/admin/events/:id of the version named in If-Match, and answers
// 204 No Content. An announced event can't be deleted (409): it is cancelled instead.
func (h eventHandler) delete(c *gin.Context) {
	id, ok := eventID(c)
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

// eventRequest is the JSON body of POST /events; PATCH /events/{id} checks its body against it
// too. The hall isn't in it (it is the layout's), nor the status (the lifecycle's requests).
//
// Times are strings, RFC 3339 with their offset ("2027-03-14T20:00:00+03:00"), parsed by toInput
// rather than by encoding/json: a time it can't read would then be a plain error without the
// field's name, and the client would only learn that the body is wrong, not which time.
type eventRequest struct {
	LayoutID          uuid.UUID  `json:"layout_id"`
	SeriesID          *uuid.UUID `json:"series_id"`
	Name              string     `json:"name"`
	Description       *string    `json:"description"`
	StartsAt          string     `json:"starts_at"`
	EndsAt            string     `json:"ends_at"`
	DoorsOpenAt       *string    `json:"doors_open_at"`
	HallReservedFrom  *string    `json:"hall_reserved_from"`
	HallReservedUntil *string    `json:"hall_reserved_until"`
	OnSaleAt          *string    `json:"on_sale_at"`
	OffSaleAt         *string    `json:"off_sale_at"`
	Currency          string     `json:"currency"`
	PerCustomerLimit  *int       `json:"per_customer_limit"`
}

// toInput returns the request as the service's input, or a problem for every time it can't read.
// A missing required time stays the zero time, which the service reports as "is required".
func (r eventRequest) toInput() (event.EventInput, []event.FieldError) {
	var p timeParser
	in := event.EventInput{
		LayoutID: r.LayoutID, SeriesID: r.SeriesID, Name: r.Name, Description: r.Description,
		StartsAt: p.required("starts_at", r.StartsAt), EndsAt: p.required("ends_at", r.EndsAt),
		DoorsOpenAt:       p.optional("doors_open_at", r.DoorsOpenAt),
		HallReservedFrom:  p.optional("hall_reserved_from", r.HallReservedFrom),
		HallReservedUntil: p.optional("hall_reserved_until", r.HallReservedUntil),
		OnSaleAt:          p.optional("on_sale_at", r.OnSaleAt),
		OffSaleAt:         p.optional("off_sale_at", r.OffSaleAt),
		Currency:          r.Currency, PerCustomerLimit: r.PerCustomerLimit,
	}
	return in, p.problems
}

// timeParser parses the times of a request and collects a problem for each it can't read.
type timeParser struct {
	problems []event.FieldError
}

// timeFormat is how a time is written in a request: RFC 3339 with its offset. The offset is
// required, so an instant never depends on the server's time zone.
const timeFormat = "a time like 2027-03-14T20:00:00+03:00 (RFC 3339, with its offset)"

func (p *timeParser) required(field, s string) time.Time {
	if s == "" {
		return time.Time{} // missing: the service says "is required"
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		p.problems = append(p.problems, event.FieldError{Field: field, Message: "must be " + timeFormat})
	}
	return t
}

func (p *timeParser) optional(field string, s *string) *time.Time {
	if s == nil {
		return nil
	}
	return new(p.required(field, *s))
}

// eventPatch is the JSON body of PATCH /events/{id}: any subset of eventRequest's fields, with
// the three states of patchField (left out, null, a value).
type eventPatch struct {
	LayoutID          patchField[uuid.UUID] `json:"layout_id"`
	SeriesID          patchField[uuid.UUID] `json:"series_id"`
	Name              patchField[string]    `json:"name"`
	Description       patchField[string]    `json:"description"`
	StartsAt          patchField[string]    `json:"starts_at"`
	EndsAt            patchField[string]    `json:"ends_at"`
	DoorsOpenAt       patchField[string]    `json:"doors_open_at"`
	HallReservedFrom  patchField[string]    `json:"hall_reserved_from"`
	HallReservedUntil patchField[string]    `json:"hall_reserved_until"`
	OnSaleAt          patchField[string]    `json:"on_sale_at"`
	OffSaleAt         patchField[string]    `json:"off_sale_at"`
	Currency          patchField[string]    `json:"currency"`
	PerCustomerLimit  patchField[int]       `json:"per_customer_limit"`
}

// eventPatchTimes are the times a patch sends, parsed.
type eventPatchTimes struct {
	startsAt, endsAt                         patchField[time.Time]
	doorsOpenAt, reservedFrom, reservedUntil patchField[time.Time]
	onSaleAt, offSaleAt                      patchField[time.Time]
}

// times parses the patch's times, or returns a problem for every one it can't read.
func (p eventPatch) times() (eventPatchTimes, []event.FieldError) {
	var parser timeParser
	parse := func(field string, f patchField[string]) patchField[time.Time] {
		out := patchField[time.Time]{Set: f.Set, Null: f.Null}
		if f.Set && !f.Null {
			out.Value = parser.required(field, f.Value)
		}
		return out
	}
	t := eventPatchTimes{
		startsAt:      parse("starts_at", p.StartsAt),
		endsAt:        parse("ends_at", p.EndsAt),
		doorsOpenAt:   parse("doors_open_at", p.DoorsOpenAt),
		reservedFrom:  parse("hall_reserved_from", p.HallReservedFrom),
		reservedUntil: parse("hall_reserved_until", p.HallReservedUntil),
		onSaleAt:      parse("on_sale_at", p.OnSaleAt),
		offSaleAt:     parse("off_sale_at", p.OffSaleAt),
	}
	return t, parser.problems
}

// apply changes in, the event's current values, by the patch and its parsed times. null clears
// the optional fields; for the required ones it empties them (the zero time for a time), which
// the service reports as "is required".
func (p eventPatch) apply(in *event.EventInput, t eventPatchTimes) {
	setRequired(p.LayoutID, &in.LayoutID)
	setOptional(p.SeriesID, &in.SeriesID) // null takes the event out of its series
	setRequired(p.Name, &in.Name)
	setOptional(p.Description, &in.Description)
	setRequired(t.startsAt, &in.StartsAt)
	setRequired(t.endsAt, &in.EndsAt)
	setOptional(t.doorsOpenAt, &in.DoorsOpenAt)
	setOptional(t.reservedFrom, &in.HallReservedFrom)
	setOptional(t.reservedUntil, &in.HallReservedUntil)
	setOptional(t.onSaleAt, &in.OnSaleAt)
	setOptional(t.offSaleAt, &in.OffSaleAt)
	setRequired(p.Currency, &in.Currency)
	setOptional(p.PerCustomerLimit, &in.PerCustomerLimit)
}

// apply changes the event's times by the parsed patch, as eventPatch.apply does for the same
// fields: null clears an optional time, and empties a required one (the service says "is
// required").
func (t eventPatchTimes) apply(times *event.EventTimes) {
	setRequired(t.startsAt, &times.StartsAt)
	setRequired(t.endsAt, &times.EndsAt)
	setOptional(t.doorsOpenAt, &times.DoorsOpenAt)
	setOptional(t.reservedFrom, &times.HallReservedFrom)
	setOptional(t.reservedUntil, &times.HallReservedUntil)
	setOptional(t.onSaleAt, &times.OnSaleAt)
	setOptional(t.offSaleAt, &times.OffSaleAt)
}

// eventResponse is the JSON form of an event. Times are in UTC; a client shows them in the
// venue's time zone. Optional values, and the lifecycle's times that haven't happened, are null.
type eventResponse struct {
	ID                uuid.UUID         `json:"id"`
	LayoutID          uuid.UUID         `json:"layout_id"`
	HallID            uuid.UUID         `json:"hall_id"`
	SeriesID          *uuid.UUID        `json:"series_id"`
	Name              string            `json:"name"`
	Description       *string           `json:"description"`
	StartsAt          time.Time         `json:"starts_at"`
	EndsAt            time.Time         `json:"ends_at"`
	DoorsOpenAt       *time.Time        `json:"doors_open_at"`
	HallReservedFrom  *time.Time        `json:"hall_reserved_from"`
	HallReservedUntil *time.Time        `json:"hall_reserved_until"`
	OnSaleAt          *time.Time        `json:"on_sale_at"`
	OffSaleAt         *time.Time        `json:"off_sale_at"`
	Currency          string            `json:"currency"`
	PerCustomerLimit  *int              `json:"per_customer_limit"`
	Status            event.EventStatus `json:"status"`
	SubmittedAt       *time.Time        `json:"submitted_at"`
	ConfirmedAt       *time.Time        `json:"confirmed_at"`
	AnnouncedAt       *time.Time        `json:"announced_at"`
	CancelledAt       *time.Time        `json:"cancelled_at"`
	DeclineReason     *string           `json:"decline_reason"`
	RescheduledAt     *time.Time        `json:"rescheduled_at"`
	Version           int               `json:"version"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

func toEventResponse(e event.Event) eventResponse {
	return eventResponse{
		ID: e.ID, LayoutID: e.LayoutID, HallID: e.HallID, SeriesID: e.SeriesID,
		Name: e.Name, Description: e.Description,
		StartsAt: e.StartsAt.UTC(), EndsAt: e.EndsAt.UTC(), DoorsOpenAt: utc(e.DoorsOpenAt),
		HallReservedFrom: utc(e.HallReservedFrom), HallReservedUntil: utc(e.HallReservedUntil),
		OnSaleAt: utc(e.OnSaleAt), OffSaleAt: utc(e.OffSaleAt),
		Currency: e.Currency, PerCustomerLimit: e.PerCustomerLimit, Status: e.Status,
		SubmittedAt: utc(e.SubmittedAt), ConfirmedAt: utc(e.ConfirmedAt), AnnouncedAt: utc(e.AnnouncedAt),
		CancelledAt: utc(e.CancelledAt), DeclineReason: e.DeclineReason, RescheduledAt: utc(e.RescheduledAt),
		Version: e.Version, CreatedAt: e.CreatedAt.UTC(), UpdatedAt: e.UpdatedAt.UTC(),
	}
}

// utc returns an optional time in UTC.
func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return new(t.UTC())
}

// eventListResponse is the JSON form of one page: {"events": [...], "next_cursor": "..."}, like
// venueListResponse.
type eventListResponse struct {
	Events     []eventResponse `json:"events"`
	NextCursor *string         `json:"next_cursor"`
}

func toEventListResponse(page event.EventPage) eventListResponse {
	r := eventListResponse{Events: make([]eventResponse, len(page.Events))} // [] when empty, not null
	for i, e := range page.Events {
		r.Events[i] = toEventResponse(e)
	}
	if page.Next != nil {
		r.NextCursor = new(encodeEventCursor(*page.Next))
	}
	return r
}

// eventCursorJSON is what a cursor holds: the start time and id of the last event of a page.
type eventCursorJSON struct {
	StartsAt time.Time `json:"starts_at"`
	ID       uuid.UUID `json:"id"`
}

// encodeEventCursor turns a cursor into opaque text, like encodeVenueCursor.
func encodeEventCursor(cursor event.EventCursor) string {
	b, _ := json.Marshal(eventCursorJSON{StartsAt: cursor.StartsAt, ID: cursor.ID}) // a time and a UUID always encode
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeEventCursor is encodeEventCursor in reverse.
func decodeEventCursor(s string) (event.EventCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return event.EventCursor{}, err
	}
	var cursor eventCursorJSON
	if err := json.Unmarshal(b, &cursor); err != nil {
		return event.EventCursor{}, err
	}
	return event.EventCursor{StartsAt: cursor.StartsAt, ID: cursor.ID}, nil
}
