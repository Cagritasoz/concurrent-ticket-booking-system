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

// passHandler holds the handlers of the pass routes, nested like tiers: creating and listing
// passes is /series/{id}/passes, and a pass that exists is /passes/{id}.
type passHandler struct {
	service *event.PassService
	logger  *slog.Logger
}

// passesPath is where single passes live; the Location of a new pass points into it.
const passesPath = "/api/v1/admin/passes"

// passID reads the :id part of a /passes/:id path. An id that isn't a UUID can't name a pass, so
// it is a 404; passID then writes that response and returns false.
func passID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrPassNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// writePass sends one pass with its version as the ETag.
func writePass(c *gin.Context, status int, p event.Pass) {
	setETag(c, p.Version)
	c.JSON(status, toPassResponse(p))
}

// create handles POST /api/v1/admin/series/:id/passes. It answers 201 Created with the new draft
// pass, its ETag and its URL in the Location header.
func (h passHandler) create(c *gin.Context) {
	seriesID, ok := seriesID(c)
	if !ok {
		return
	}
	var req passRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	in, problems := req.toInput()
	if len(problems) > 0 {
		writeValidationProblem(c, problems)
		return
	}
	p, err := h.service.Create(c.Request.Context(), seriesID, in)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", passesPath+"/"+p.ID.String())
	writePass(c, http.StatusCreated, p)
}

// list handles GET /api/v1/admin/series/:id/passes: every pass of the series, of every status, by
// name, as {"passes": [...]}.
func (h passHandler) list(c *gin.Context) {
	seriesID, ok := seriesID(c)
	if !ok {
		return
	}
	passes, err := h.service.List(c.Request.Context(), seriesID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := passListResponse{Passes: make([]passResponse, len(passes))} // [] when empty, not null
	for i, p := range passes {
		resp.Passes[i] = toPassResponse(p)
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/passes/:id.
func (h passHandler) get(c *gin.Context) {
	id, ok := passID(c)
	if !ok {
		return
	}
	p, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writePass(c, http.StatusOK, p)
}

// update handles PATCH /api/v1/admin/passes/:id, a JSON Merge Patch of a draft at the version
// named in If-Match, like PATCH /tiers/:id. kind and seat_selection never change, so they are
// unknown fields (400).
func (h passHandler) update(c *gin.Context) {
	id, ok := passID(c)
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
	if !decodeStrict(c, body, &passPatchShape{}) {
		return
	}
	var patch passPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode pass patch: %w", err))
		return
	}
	var parser timeParser
	onSaleAt := patchField[time.Time]{Set: patch.OnSaleAt.Set, Null: patch.OnSaleAt.Null}
	if patch.OnSaleAt.Set && !patch.OnSaleAt.Null {
		onSaleAt.Value = parser.required("on_sale_at", patch.OnSaleAt.Value)
	}
	if len(parser.problems) > 0 {
		writeValidationProblem(c, parser.problems)
		return
	}

	p, err := h.service.Update(c.Request.Context(), id, version, func(in *event.PassInput) error {
		setRequired(patch.Name, &in.Name)
		setOptional(patch.Description, &in.Description)
		setRequired(patch.Currency, &in.Currency)
		setOptional(patch.PerCustomerLimit, &in.PerCustomerLimit)
		setOptional(onSaleAt, &in.OnSaleAt)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writePass(c, http.StatusOK, p)
}

// delete handles DELETE /api/v1/admin/passes/:id of the version named in If-Match, and answers 204
// No Content. Only a draft can be deleted (409); its price options and covered events go with it.
func (h passHandler) delete(c *gin.Context) {
	id, ok := passID(c)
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

// passRequest is the JSON body of POST /series/{id}/passes. seat_selection is for seated passes
// only.
type passRequest struct {
	Name             string                   `json:"name"`
	Description      *string                  `json:"description"`
	Kind             event.TierKind           `json:"kind"`
	SeatSelection    *event.PassSeatSelection `json:"seat_selection"`
	Currency         string                   `json:"currency"`
	PerCustomerLimit *int                     `json:"per_customer_limit"`
	OnSaleAt         *string                  `json:"on_sale_at"`
}

// toInput returns the request as the service's input, or a problem if on_sale_at can't be read.
func (r passRequest) toInput() (event.PassInput, []event.FieldError) {
	var p timeParser
	in := event.PassInput{
		Name: r.Name, Description: r.Description, Kind: r.Kind, SeatSelection: r.SeatSelection,
		Currency: r.Currency, PerCustomerLimit: r.PerCustomerLimit, OnSaleAt: p.optional("on_sale_at", r.OnSaleAt),
	}
	return in, p.problems
}

// passPatchShape is the shape a PATCH /passes/{id} body is checked against: the changeable fields.
type passPatchShape struct {
	Name             string  `json:"name"`
	Description      *string `json:"description"`
	Currency         string  `json:"currency"`
	PerCustomerLimit *int    `json:"per_customer_limit"`
	OnSaleAt         *string `json:"on_sale_at"`
}

// passPatch is the JSON body of PATCH /passes/{id}: any subset of the changeable fields, with the
// three states of patchField (left out, null, a value). null clears the description, the limit
// and on_sale_at; a null name or currency becomes "", which the service refuses.
type passPatch struct {
	Name             patchField[string] `json:"name"`
	Description      patchField[string] `json:"description"`
	Currency         patchField[string] `json:"currency"`
	PerCustomerLimit patchField[int]    `json:"per_customer_limit"`
	OnSaleAt         patchField[string] `json:"on_sale_at"`
}

// passResponse is the JSON form of a pass. Times are in UTC; the lifecycle's times that haven't
// happened are null.
type passResponse struct {
	ID               uuid.UUID                `json:"id"`
	SeriesID         uuid.UUID                `json:"series_id"`
	Name             string                   `json:"name"`
	Description      *string                  `json:"description"`
	Kind             event.TierKind           `json:"kind"`
	SeatSelection    *event.PassSeatSelection `json:"seat_selection"`
	Currency         string                   `json:"currency"`
	PerCustomerLimit *int                     `json:"per_customer_limit"`
	OnSaleAt         *time.Time               `json:"on_sale_at"`
	Status           event.PassStatus         `json:"status"`
	AnnouncedAt      *time.Time               `json:"announced_at"`
	CancelledAt      *time.Time               `json:"cancelled_at"`
	Version          int                      `json:"version"`
	CreatedAt        time.Time                `json:"created_at"`
	UpdatedAt        time.Time                `json:"updated_at"`
}

func toPassResponse(p event.Pass) passResponse {
	return passResponse{
		ID: p.ID, SeriesID: p.SeriesID, Name: p.Name, Description: p.Description, Kind: p.Kind,
		SeatSelection: p.SeatSelection, Currency: p.Currency, PerCustomerLimit: p.PerCustomerLimit,
		OnSaleAt: p.OnSaleAt, Status: p.Status, AnnouncedAt: p.AnnouncedAt, CancelledAt: p.CancelledAt,
		Version: p.Version, CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(),
	}
}

// passListResponse is the JSON form of a series' passes: {"passes": [...]}.
type passListResponse struct {
	Passes []passResponse `json:"passes"`
}
