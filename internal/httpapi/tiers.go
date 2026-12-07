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

// tierHandler holds the handlers of the tier routes, nested like sections: creating and listing
// tiers is /events/{id}/tiers, and a tier that exists is /tiers/{id}.
type tierHandler struct {
	service *event.TierService
	logger  *slog.Logger
}

// tiersPath is where single tiers live; the Location of a new tier points into it.
const tiersPath = "/api/v1/admin/tiers"

// tierID reads the :id part of a /tiers/:id path. An id that isn't a UUID can't name a tier, so it
// is a 404; tierID then writes that response and returns false.
func tierID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrTierNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// writeTier sends one tier with its version as the ETag.
func writeTier(c *gin.Context, status int, tier event.Tier) {
	setETag(c, tier.Version)
	c.JSON(status, toTierResponse(tier))
}

// create handles POST /api/v1/admin/events/:id/tiers. It answers 201 Created with the new tier,
// its ETag and its URL in the Location header.
func (h tierHandler) create(c *gin.Context) {
	eventID, ok := eventID(c)
	if !ok {
		return
	}
	var req tierRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	tier, err := h.service.Create(c.Request.Context(), eventID, req.toInput())
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", tiersPath+"/"+tier.ID.String())
	writeTier(c, http.StatusCreated, tier)
}

// list handles GET /api/v1/admin/events/:id/tiers: every tier of the event in the order they were
// created, as {"tiers": [...]}.
func (h tierHandler) list(c *gin.Context) {
	eventID, ok := eventID(c)
	if !ok {
		return
	}
	tiers, err := h.service.List(c.Request.Context(), eventID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := tierListResponse{Tiers: make([]tierResponse, len(tiers))} // [] when empty, not null
	for i, tier := range tiers {
		resp.Tiers[i] = toTierResponse(tier)
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/tiers/:id.
func (h tierHandler) get(c *gin.Context) {
	id, ok := tierID(c)
	if !ok {
		return
	}
	tier, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeTier(c, http.StatusOK, tier)
}

// update handles PATCH /api/v1/admin/tiers/:id, a JSON Merge Patch of the version named in
// If-Match, like PATCH /sections/:id. kind never changes, so it is an unknown field (400).
func (h tierHandler) update(c *gin.Context) {
	id, ok := tierID(c)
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
	if !decodeStrict(c, body, &tierPatchShape{}) {
		return
	}
	var patch tierPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode tier patch: %w", err))
		return
	}

	tier, err := h.service.Update(c.Request.Context(), id, version, func(in *event.TierInput) error {
		patch.apply(in)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeTier(c, http.StatusOK, tier)
}

// delete handles DELETE /api/v1/admin/tiers/:id of the version named in If-Match, and answers 204
// No Content. Its prices are deleted with it.
func (h tierHandler) delete(c *gin.Context) {
	id, ok := tierID(c)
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

// tierRequest is the JSON body of POST /events/{id}/tiers. sold_as and sold_via are optional: seat
// and single when left out.
type tierRequest struct {
	Name             string         `json:"name"`
	Description      *string        `json:"description"`
	Kind             event.TierKind `json:"kind"`
	PerCustomerLimit *int           `json:"per_customer_limit"`
	SoldAs           *event.SoldAs  `json:"sold_as"`
	SoldVia          *event.SoldVia `json:"sold_via"`
}

func (r tierRequest) toInput() event.TierInput {
	in := event.TierInput{
		Name: r.Name, Description: r.Description, Kind: r.Kind,
		PerCustomerLimit: r.PerCustomerLimit, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaSingle,
	}
	if r.SoldAs != nil {
		in.SoldAs = *r.SoldAs
	}
	if r.SoldVia != nil {
		in.SoldVia = *r.SoldVia
	}
	return in
}

// tierPatchShape is the shape a PATCH /tiers/{id} body is checked against, like sectionPatchShape.
type tierPatchShape struct {
	Name             string        `json:"name"`
	Description      *string       `json:"description"`
	PerCustomerLimit *int          `json:"per_customer_limit"`
	SoldAs           event.SoldAs  `json:"sold_as"`
	SoldVia          event.SoldVia `json:"sold_via"`
}

// tierPatch is the JSON body of PATCH /tiers/{id}: any subset of the changeable fields, with the
// three states of patchField (left out, null, a value).
type tierPatch struct {
	Name             patchField[string]        `json:"name"`
	Description      patchField[string]        `json:"description"`
	PerCustomerLimit patchField[int]           `json:"per_customer_limit"`
	SoldAs           patchField[event.SoldAs]  `json:"sold_as"`
	SoldVia          patchField[event.SoldVia] `json:"sold_via"`
}

// apply changes in, the tier's current values, by the patch. null clears the description and the
// limit. A null name, sold_as or sold_via becomes "", which the service refuses: null never turns
// them into their defaults.
func (p tierPatch) apply(in *event.TierInput) {
	setRequired(p.Name, &in.Name)
	setOptional(p.Description, &in.Description)
	setOptional(p.PerCustomerLimit, &in.PerCustomerLimit)
	setRequired(p.SoldAs, &in.SoldAs)
	setRequired(p.SoldVia, &in.SoldVia)
}

// tierResponse is the JSON form of a tier.
type tierResponse struct {
	ID               uuid.UUID      `json:"id"`
	EventID          uuid.UUID      `json:"event_id"`
	Name             string         `json:"name"`
	Description      *string        `json:"description"`
	Kind             event.TierKind `json:"kind"`
	PerCustomerLimit *int           `json:"per_customer_limit"`
	SoldAs           event.SoldAs   `json:"sold_as"`
	SoldVia          event.SoldVia  `json:"sold_via"`
	Version          int            `json:"version"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
}

func toTierResponse(t event.Tier) tierResponse {
	return tierResponse{
		ID: t.ID, EventID: t.EventID, Name: t.Name, Description: t.Description, Kind: t.Kind,
		PerCustomerLimit: t.PerCustomerLimit, SoldAs: t.SoldAs, SoldVia: t.SoldVia, Version: t.Version,
		CreatedAt: t.CreatedAt.UTC(), UpdatedAt: t.UpdatedAt.UTC(),
	}
}

// tierListResponse is the JSON form of an event's tiers: {"tiers": [...]}.
type tierListResponse struct {
	Tiers []tierResponse `json:"tiers"`
}
