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

// tierPriceHandler holds the handlers of the price routes. A price has no id of its own: it is
// the price of a ticket type in a tier, so it lives at /tiers/{id}/prices/{ticket_type_id}. The
// whole price matrix of an event is /events/{id}/prices.
type tierPriceHandler struct {
	service *event.TierPriceService
	logger  *slog.Logger
}

// tierPricePath is the URL of the price of a ticket type in a tier.
func tierPricePath(tierID, ticketTypeID uuid.UUID) string {
	return fmt.Sprintf("%s/%s/prices/%s", tiersPath, tierID, ticketTypeID)
}

// tierPriceIDs reads the :id and :ticket_type_id parts of a /tiers/:id/prices/:ticket_type_id
// path. An id that isn't a UUID can't name a price, so it is a 404; tierPriceIDs then writes that
// response and returns false.
func tierPriceIDs(c *gin.Context) (tierID, ticketTypeID uuid.UUID, ok bool) {
	tierID, err := uuid.Parse(c.Param("id"))
	if err == nil {
		ticketTypeID, err = uuid.Parse(c.Param("ticket_type_id"))
	}
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrTierPriceNotFound.Error())
		return uuid.UUID{}, uuid.UUID{}, false
	}
	return tierID, ticketTypeID, true
}

// writeTierPrice sends one price with its version as the ETag.
func writeTierPrice(c *gin.Context, status int, price event.TierPrice) {
	setETag(c, price.Version)
	c.JSON(status, toTierPriceResponse(price))
}

// create handles POST /api/v1/admin/tiers/:id/prices. It answers 201 Created with the new price,
// its ETag and its URL in the Location header.
func (h tierPriceHandler) create(c *gin.Context) {
	tierID, ok := tierID(c)
	if !ok {
		return
	}
	var req tierPriceRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	price, err := h.service.Create(c.Request.Context(), tierID,
		event.TierPriceInput{TicketTypeID: req.TicketTypeID, Amount: req.Amount})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", tierPricePath(price.TierID, price.TicketTypeID))
	writeTierPrice(c, http.StatusCreated, price)
}

// list handles GET /api/v1/admin/events/:id/prices: every price of the event, row by row of the
// price matrix (by tier, then by ticket type, each in creation order), as {"prices": [...]}.
func (h tierPriceHandler) list(c *gin.Context) {
	eventID, ok := eventID(c)
	if !ok {
		return
	}
	prices, err := h.service.List(c.Request.Context(), eventID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := tierPriceListResponse{Prices: make([]tierPriceResponse, len(prices))} // [] when empty, not null
	for i, price := range prices {
		resp.Prices[i] = toTierPriceResponse(price)
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/tiers/:id/prices/:ticket_type_id.
func (h tierPriceHandler) get(c *gin.Context) {
	tierID, ticketTypeID, ok := tierPriceIDs(c)
	if !ok {
		return
	}
	price, err := h.service.Get(c.Request.Context(), tierID, ticketTypeID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeTierPrice(c, http.StatusOK, price)
}

// update handles PATCH /api/v1/admin/tiers/:id/prices/:ticket_type_id, a JSON Merge Patch of the
// version named in If-Match, like PATCH /tiers/:id. Only the amount changes.
func (h tierPriceHandler) update(c *gin.Context) {
	tierID, ticketTypeID, ok := tierPriceIDs(c)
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
	if !decodeStrict(c, body, &tierPricePatchShape{}) {
		return
	}
	var patch tierPricePatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode price patch: %w", err))
		return
	}

	price, err := h.service.Update(c.Request.Context(), tierID, ticketTypeID, version, func(amount **int64) error {
		setOptional(patch.Amount, amount) // null becomes nil, which the service refuses as missing
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeTierPrice(c, http.StatusOK, price)
}

// delete handles DELETE /api/v1/admin/tiers/:id/prices/:ticket_type_id of the version named in
// If-Match, and answers 204 No Content. The ticket type is then no longer sold in the tier.
func (h tierPriceHandler) delete(c *gin.Context) {
	tierID, ticketTypeID, ok := tierPriceIDs(c)
	if !ok {
		return
	}
	version, ok := ifMatchVersion(c)
	if !ok {
		return
	}
	if err := h.service.Delete(c.Request.Context(), tierID, ticketTypeID, version); err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// tierPriceRequest is the JSON body of POST /tiers/{id}/prices. amount is in minor units of the
// event's currency (45000 is 450.00 TRY) and required: left out, it is an error, not a free
// ticket.
type tierPriceRequest struct {
	TicketTypeID uuid.UUID `json:"ticket_type_id"`
	Amount       *int64    `json:"amount"`
}

// tierPricePatchShape is the shape a PATCH body is checked against, like tierPatchShape: only the
// amount can change.
type tierPricePatchShape struct {
	Amount *int64 `json:"amount"`
}

// tierPricePatch is the JSON body of PATCH /tiers/{id}/prices/{ticket_type_id}.
type tierPricePatch struct {
	Amount patchField[int64] `json:"amount"`
}

// tierPriceResponse is the JSON form of a price.
type tierPriceResponse struct {
	TierID       uuid.UUID `json:"tier_id"`
	TicketTypeID uuid.UUID `json:"ticket_type_id"`
	EventID      uuid.UUID `json:"event_id"`
	Amount       int64     `json:"amount"`
	Version      int       `json:"version"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func toTierPriceResponse(p event.TierPrice) tierPriceResponse {
	return tierPriceResponse{
		TierID: p.TierID, TicketTypeID: p.TicketTypeID, EventID: p.EventID, Amount: p.Amount,
		Version: p.Version, CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(),
	}
}

// tierPriceListResponse is the JSON form of an event's prices: {"prices": [...]}.
type tierPriceListResponse struct {
	Prices []tierPriceResponse `json:"prices"`
}
