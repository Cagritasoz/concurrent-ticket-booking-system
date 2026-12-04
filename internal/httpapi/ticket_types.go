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

// ticketTypeHandler holds the handlers of the ticket type routes, nested like tiers: creating and
// listing types is /events/{id}/ticket-types, and a type that exists is /ticket-types/{id}.
type ticketTypeHandler struct {
	service *event.TicketTypeService
	logger  *slog.Logger
}

// ticketTypesPath is where single ticket types live; the Location of a new type points into it.
const ticketTypesPath = "/api/v1/admin/ticket-types"

// ticketTypeID reads the :id part of a /ticket-types/:id path. An id that isn't a UUID can't name
// a ticket type, so it is a 404; ticketTypeID then writes that response and returns false.
func ticketTypeID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrTicketTypeNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// writeTicketType sends one ticket type with its version as the ETag.
func writeTicketType(c *gin.Context, status int, ticketType event.TicketType) {
	setETag(c, ticketType.Version)
	c.JSON(status, toTicketTypeResponse(ticketType))
}

// create handles POST /api/v1/admin/events/:id/ticket-types. It answers 201 Created with the new
// type, its ETag and its URL in the Location header.
func (h ticketTypeHandler) create(c *gin.Context) {
	eventID, ok := eventID(c)
	if !ok {
		return
	}
	var req ticketTypeRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	ticketType, err := h.service.Create(c.Request.Context(), eventID, req.toInput())
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", ticketTypesPath+"/"+ticketType.ID.String())
	writeTicketType(c, http.StatusCreated, ticketType)
}

// list handles GET /api/v1/admin/events/:id/ticket-types: every ticket type of the event, admin-only
// ones included, in the order they were created, as {"ticket_types": [...]}.
func (h ticketTypeHandler) list(c *gin.Context) {
	eventID, ok := eventID(c)
	if !ok {
		return
	}
	types, err := h.service.List(c.Request.Context(), eventID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := ticketTypeListResponse{TicketTypes: make([]ticketTypeResponse, len(types))} // [] when empty
	for i, ticketType := range types {
		resp.TicketTypes[i] = toTicketTypeResponse(ticketType)
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/ticket-types/:id.
func (h ticketTypeHandler) get(c *gin.Context) {
	id, ok := ticketTypeID(c)
	if !ok {
		return
	}
	ticketType, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeTicketType(c, http.StatusOK, ticketType)
}

// update handles PATCH /api/v1/admin/ticket-types/:id, a JSON Merge Patch of the version named in
// If-Match, like PATCH /tiers/:id.
func (h ticketTypeHandler) update(c *gin.Context) {
	id, ok := ticketTypeID(c)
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
	if !decodeStrict(c, body, &ticketTypePatchShape{}) {
		return
	}
	var patch ticketTypePatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode ticket type patch: %w", err))
		return
	}

	ticketType, err := h.service.Update(c.Request.Context(), id, version, func(in *event.TicketTypeInput) error {
		patch.apply(in)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeTicketType(c, http.StatusOK, ticketType)
}

// delete handles DELETE /api/v1/admin/ticket-types/:id of the version named in If-Match, and
// answers 204 No Content. Its prices are deleted with it.
func (h ticketTypeHandler) delete(c *gin.Context) {
	id, ok := ticketTypeID(c)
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

// ticketTypeRequest is the JSON body of POST /events/{id}/ticket-types. visibility is optional:
// public when left out, like the column's default.
type ticketTypeRequest struct {
	Name        string            `json:"name"`
	Description *string           `json:"description"`
	Visibility  *event.Visibility `json:"visibility"`
}

func (r ticketTypeRequest) toInput() event.TicketTypeInput {
	in := event.TicketTypeInput{Name: r.Name, Description: r.Description, Visibility: event.VisibilityPublic}
	if r.Visibility != nil {
		in.Visibility = *r.Visibility
	}
	return in
}

// ticketTypePatchShape is the shape a PATCH /ticket-types/{id} body is checked against, like
// tierPatchShape.
type ticketTypePatchShape struct {
	Name        string           `json:"name"`
	Description *string          `json:"description"`
	Visibility  event.Visibility `json:"visibility"`
}

// ticketTypePatch is the JSON body of PATCH /ticket-types/{id}: any subset of the fields, with the
// three states of patchField (left out, null, a value).
type ticketTypePatch struct {
	Name        patchField[string]           `json:"name"`
	Description patchField[string]           `json:"description"`
	Visibility  patchField[event.Visibility] `json:"visibility"`
}

// apply changes in, the type's current values, by the patch. null clears the description. A null
// name or visibility becomes "", which the service refuses: null never turns visibility into its
// default.
func (p ticketTypePatch) apply(in *event.TicketTypeInput) {
	setRequired(p.Name, &in.Name)
	setOptional(p.Description, &in.Description)
	setRequired(p.Visibility, &in.Visibility)
}

// ticketTypeResponse is the JSON form of a ticket type.
type ticketTypeResponse struct {
	ID          uuid.UUID        `json:"id"`
	EventID     uuid.UUID        `json:"event_id"`
	Name        string           `json:"name"`
	Description *string          `json:"description"`
	Visibility  event.Visibility `json:"visibility"`
	Version     int              `json:"version"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
}

func toTicketTypeResponse(t event.TicketType) ticketTypeResponse {
	return ticketTypeResponse{
		ID: t.ID, EventID: t.EventID, Name: t.Name, Description: t.Description, Visibility: t.Visibility,
		Version: t.Version, CreatedAt: t.CreatedAt.UTC(), UpdatedAt: t.UpdatedAt.UTC(),
	}
}

// ticketTypeListResponse is the JSON form of an event's ticket types: {"ticket_types": [...]}.
type ticketTypeListResponse struct {
	TicketTypes []ticketTypeResponse `json:"ticket_types"`
}
