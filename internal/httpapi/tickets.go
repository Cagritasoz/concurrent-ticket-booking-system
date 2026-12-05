package httpapi

import (
	"log/slog"
	"net/http"
	"uuid"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// ticketHandler holds the handlers that give tiers what they sell. Putting seats in a tier is
// POST /tiers/{id}/seats: it creates the seats' tickets. Taking them out is
// POST /tiers/{id}/seats/remove: it deletes them.
type ticketHandler struct {
	service *event.TicketService
	logger  *slog.Logger
}

// addSeats handles POST /api/v1/admin/tiers/:id/seats. It answers 200 OK with how many tickets
// it created and moved; a repeated request creates none. Not 201: no single new resource has a
// URL, the tier gained seats.
func (h ticketHandler) addSeats(c *gin.Context) {
	tierID, ok := tierID(c)
	if !ok {
		return
	}
	var req addSeatsRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	added, err := h.service.AddSeats(c.Request.Context(), tierID,
		event.SeatSelection{SectionIDs: req.SectionIDs, SeatIDs: req.SeatIDs}, req.Move)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, addSeatsResponse{Created: added.Created, Moved: added.Moved})
}

// addSeatsRequest is the JSON body of POST /tiers/{id}/seats, e.g.
//
//	{"section_ids": ["<Block 101>"], "seat_ids": ["<102 A-1>", "<102 A-2>"], "move": false}
//
// Either list may be left out. move (false when left out) moves seats that are in another tier of
// the event to this one, instead of refusing the request.
type addSeatsRequest struct {
	SectionIDs []uuid.UUID `json:"section_ids"`
	SeatIDs    []uuid.UUID `json:"seat_ids"`
	Move       bool        `json:"move"`
}

// addSeatsResponse is the JSON answer of POST /tiers/{id}/seats.
type addSeatsResponse struct {
	Created int `json:"created"`
	Moved   int `json:"moved"`
}

// removeSeats handles POST /api/v1/admin/tiers/:id/seats/remove. It answers 200 OK with how many
// tickets it deleted; seats in another tier, or in none, are left alone, so a repeated request
// removes none. It is a POST action rather than DELETE /tiers/{id}/seats: the selection is a
// JSON body (up to 50,000 seats), and a DELETE's body is dropped by many clients and proxies.
func (h ticketHandler) removeSeats(c *gin.Context) {
	tierID, ok := tierID(c)
	if !ok {
		return
	}
	var req removeSeatsRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	removed, err := h.service.RemoveSeats(c.Request.Context(), tierID,
		event.SeatSelection{SectionIDs: req.SectionIDs, SeatIDs: req.SeatIDs})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, removeSeatsResponse{Removed: removed})
}

// removeSeatsRequest is the JSON body of POST /tiers/{id}/seats/remove: the same selection as
// adding, without move, e.g.
//
//	{"section_ids": ["<Block 101>"], "seat_ids": ["<102 A-1>"]}
type removeSeatsRequest struct {
	SectionIDs []uuid.UUID `json:"section_ids"`
	SeatIDs    []uuid.UUID `json:"seat_ids"`
}

// removeSeatsResponse is the JSON answer of POST /tiers/{id}/seats/remove.
type removeSeatsResponse struct {
	Removed int `json:"removed"`
}
