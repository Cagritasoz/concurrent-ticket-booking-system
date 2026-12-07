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

// passEventHandler holds the handlers of the events a pass covers. A row has no id of its own: it
// is an event of the pass, so it lives at /passes/{id}/events/{event_id}, like a tier price.
type passEventHandler struct {
	service *event.PassEventService
	logger  *slog.Logger
}

// passEventPath is the URL of an event of a pass.
func passEventPath(passID, eventID uuid.UUID) string {
	return fmt.Sprintf("%s/%s/events/%s", passesPath, passID, eventID)
}

// passEventIDs reads the :id and :event_id parts of a /passes/:id/events/:event_id path. An id that
// isn't a UUID can't name a covered event, so it is a 404; passEventIDs then writes that response
// and returns false.
func passEventIDs(c *gin.Context) (passID, eventID uuid.UUID, ok bool) {
	passID, err := uuid.Parse(c.Param("id"))
	if err == nil {
		eventID, err = uuid.Parse(c.Param("event_id"))
	}
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrPassEventNotFound.Error())
		return uuid.UUID{}, uuid.UUID{}, false
	}
	return passID, eventID, true
}

// writePassEvent sends one covered event with its version as the ETag.
func writePassEvent(c *gin.Context, status int, pe event.PassEvent) {
	setETag(c, pe.Version)
	c.JSON(status, toPassEventResponse(pe))
}

// create handles POST /api/v1/admin/passes/:id/events. It answers 201 Created with the new row, its
// ETag and its URL in the Location header.
func (h passEventHandler) create(c *gin.Context) {
	passID, ok := passID(c)
	if !ok {
		return
	}
	var req passEventRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	pe, err := h.service.Create(c.Request.Context(), passID, event.PassEventInput{EventID: req.EventID, TierID: req.TierID})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", passEventPath(pe.PassID, pe.EventID))
	writePassEvent(c, http.StatusCreated, pe)
}

// list handles GET /api/v1/admin/passes/:id/events: the events the pass covers, by their start
// time, as {"events": [...]}.
func (h passEventHandler) list(c *gin.Context) {
	passID, ok := passID(c)
	if !ok {
		return
	}
	events, err := h.service.List(c.Request.Context(), passID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := passEventListResponse{Events: make([]passEventResponse, len(events))} // [] when empty, not null
	for i, pe := range events {
		resp.Events[i] = toPassEventResponse(pe)
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/passes/:id/events/:event_id.
func (h passEventHandler) get(c *gin.Context) {
	passID, eventID, ok := passEventIDs(c)
	if !ok {
		return
	}
	pe, err := h.service.Get(c.Request.Context(), passID, eventID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writePassEvent(c, http.StatusOK, pe)
}

// update handles PATCH /api/v1/admin/passes/:id/events/:event_id, a JSON Merge Patch of the
// version named in If-Match, like PATCH /tiers/:id/prices/:ticket_type_id. Only the tier changes.
func (h passEventHandler) update(c *gin.Context) {
	passID, eventID, ok := passEventIDs(c)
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
	if !decodeStrict(c, body, &passEventPatchShape{}) {
		return
	}
	var patch passEventPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode pass event patch: %w", err))
		return
	}

	pe, err := h.service.Update(c.Request.Context(), passID, eventID, version, func(tierID *uuid.UUID) error {
		setRequired(patch.TierID, tierID) // null becomes the nil UUID, which the service refuses
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writePassEvent(c, http.StatusOK, pe)
}

// delete handles DELETE /api/v1/admin/passes/:id/events/:event_id of the version named in
// If-Match, and answers 204 No Content: the pass no longer covers the event.
func (h passEventHandler) delete(c *gin.Context) {
	passID, eventID, ok := passEventIDs(c)
	if !ok {
		return
	}
	version, ok := ifMatchVersion(c)
	if !ok {
		return
	}
	if err := h.service.Delete(c.Request.Context(), passID, eventID, version); err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// passEventRequest is the JSON body of POST /passes/{id}/events: the event and the tier of that
// event the pass's ticket comes from. Both are required.
type passEventRequest struct {
	EventID uuid.UUID `json:"event_id"`
	TierID  uuid.UUID `json:"tier_id"`
}

// passEventPatchShape is the shape a PATCH body is checked against: only the tier can change.
type passEventPatchShape struct {
	TierID *uuid.UUID `json:"tier_id"`
}

// passEventPatch is the JSON body of PATCH /passes/{id}/events/{event_id}.
type passEventPatch struct {
	TierID patchField[uuid.UUID] `json:"tier_id"`
}

// passEventResponse is the JSON form of an event a pass covers.
type passEventResponse struct {
	PassID    uuid.UUID `json:"pass_id"`
	EventID   uuid.UUID `json:"event_id"`
	TierID    uuid.UUID `json:"tier_id"`
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toPassEventResponse(pe event.PassEvent) passEventResponse {
	return passEventResponse{
		PassID: pe.PassID, EventID: pe.EventID, TierID: pe.TierID, Version: pe.Version,
		CreatedAt: pe.CreatedAt.UTC(), UpdatedAt: pe.UpdatedAt.UTC(),
	}
}

// passEventListResponse is the JSON form of a pass's events: {"events": [...]}.
type passEventListResponse struct {
	Events []passEventResponse `json:"events"`
}
