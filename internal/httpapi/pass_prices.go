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

// passPriceHandler holds the handlers of a pass's price options, nested like ticket types:
// creating and listing options is /passes/{id}/prices, and an option that exists is
// /pass-prices/{id}.
type passPriceHandler struct {
	service *event.PassPriceService
	logger  *slog.Logger
}

// passPricesPath is where single price options live; the Location of a new option points into it.
const passPricesPath = "/api/v1/admin/pass-prices"

// passPriceID reads the :id part of a /pass-prices/:id path. An id that isn't a UUID can't name an
// option, so it is a 404; passPriceID then writes that response and returns false.
func passPriceID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrPassPriceNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// writePassPrice sends one price option with its version as the ETag.
func writePassPrice(c *gin.Context, status int, p event.PassPrice) {
	setETag(c, p.Version)
	c.JSON(status, toPassPriceResponse(p))
}

// create handles POST /api/v1/admin/passes/:id/prices. It answers 201 Created with the new option,
// its ETag and its URL in the Location header.
func (h passPriceHandler) create(c *gin.Context) {
	passID, ok := passID(c)
	if !ok {
		return
	}
	var req passPriceRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	p, err := h.service.Create(c.Request.Context(), passID, req.toInput())
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", passPricesPath+"/"+p.ID.String())
	writePassPrice(c, http.StatusCreated, p)
}

// list handles GET /api/v1/admin/passes/:id/prices: every option of the pass, admin-only ones
// included, in the order they were created, as {"prices": [...]}.
func (h passPriceHandler) list(c *gin.Context) {
	passID, ok := passID(c)
	if !ok {
		return
	}
	prices, err := h.service.List(c.Request.Context(), passID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := passPriceListResponse{Prices: make([]passPriceResponse, len(prices))} // [] when empty, not null
	for i, p := range prices {
		resp.Prices[i] = toPassPriceResponse(p)
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/pass-prices/:id.
func (h passPriceHandler) get(c *gin.Context) {
	id, ok := passPriceID(c)
	if !ok {
		return
	}
	p, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writePassPrice(c, http.StatusOK, p)
}

// update handles PATCH /api/v1/admin/pass-prices/:id, a JSON Merge Patch of the version named in
// If-Match, like PATCH /ticket-types/:id.
func (h passPriceHandler) update(c *gin.Context) {
	id, ok := passPriceID(c)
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
	if !decodeStrict(c, body, &passPricePatchShape{}) {
		return
	}
	var patch passPricePatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode pass price patch: %w", err))
		return
	}

	p, err := h.service.Update(c.Request.Context(), id, version, func(in *event.PassPriceInput) error {
		patch.apply(in)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writePassPrice(c, http.StatusOK, p)
}

// delete handles DELETE /api/v1/admin/pass-prices/:id of the version named in If-Match, and answers
// 204 No Content.
func (h passPriceHandler) delete(c *gin.Context) {
	id, ok := passPriceID(c)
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

// passPriceRequest is the JSON body of POST /passes/{id}/prices. amount is in minor units of the
// pass's currency and required; visibility is optional, public when left out.
type passPriceRequest struct {
	Name        string            `json:"name"`
	Description *string           `json:"description"`
	Amount      *int64            `json:"amount"`
	Visibility  *event.Visibility `json:"visibility"`
}

func (r passPriceRequest) toInput() event.PassPriceInput {
	in := event.PassPriceInput{Name: r.Name, Description: r.Description, Amount: r.Amount, Visibility: event.VisibilityPublic}
	if r.Visibility != nil {
		in.Visibility = *r.Visibility
	}
	return in
}

// passPricePatchShape is the shape a PATCH /pass-prices/{id} body is checked against.
type passPricePatchShape struct {
	Name        string           `json:"name"`
	Description *string          `json:"description"`
	Amount      *int64           `json:"amount"`
	Visibility  event.Visibility `json:"visibility"`
}

// passPricePatch is the JSON body of PATCH /pass-prices/{id}: any subset of the fields, with the
// three states of patchField (left out, null, a value).
type passPricePatch struct {
	Name        patchField[string]           `json:"name"`
	Description patchField[string]           `json:"description"`
	Amount      patchField[int64]            `json:"amount"`
	Visibility  patchField[event.Visibility] `json:"visibility"`
}

// apply changes in, the option's current values, by the patch. null clears the description. A null
// name or visibility becomes "", and a null amount nil (missing), which the service refuses: null
// is never a free pass.
func (p passPricePatch) apply(in *event.PassPriceInput) {
	setRequired(p.Name, &in.Name)
	setOptional(p.Description, &in.Description)
	setOptional(p.Amount, &in.Amount)
	setRequired(p.Visibility, &in.Visibility)
}

// passPriceResponse is the JSON form of a price option.
type passPriceResponse struct {
	ID          uuid.UUID        `json:"id"`
	PassID      uuid.UUID        `json:"pass_id"`
	Name        string           `json:"name"`
	Description *string          `json:"description"`
	Amount      int64            `json:"amount"`
	Visibility  event.Visibility `json:"visibility"`
	Version     int              `json:"version"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
}

func toPassPriceResponse(p event.PassPrice) passPriceResponse {
	return passPriceResponse{
		ID: p.ID, PassID: p.PassID, Name: p.Name, Description: p.Description, Amount: p.Amount,
		Visibility: p.Visibility, Version: p.Version, CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(),
	}
}

// passPriceListResponse is the JSON form of a pass's price options: {"prices": [...]}.
type passPriceListResponse struct {
	Prices []passPriceResponse `json:"prices"`
}
