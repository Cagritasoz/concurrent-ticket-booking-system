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
// POST /tiers/{id}/seats/remove: it deletes them. A standing tier is given places instead:
// PUT /tiers/{id}/places/{section_id} sets how many of a standing section it has.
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

// setPlaces handles PUT /api/v1/admin/tiers/:id/places/:section_id. It sets how many places of
// the standing section the standing tier has, and answers 200 OK with the number and the tickets
// that created or deleted. PUT, since it sets a value: the same request again changes nothing.
// Tickets have no version, so no If-Match: the event's lock orders concurrent changes.
func (h ticketHandler) setPlaces(c *gin.Context) {
	tierID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrTierNotFound.Error())
		return
	}
	sectionID, err := uuid.Parse(c.Param("section_id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrSectionNotFound.Error())
		return
	}
	var req setPlacesRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	change, err := h.service.SetPlaces(c.Request.Context(), tierID, sectionID, req.Places)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, setPlacesResponse{SectionID: sectionID, Places: change.Places,
		Created: change.Created, Deleted: change.Deleted})
}

// setPlacesRequest is the JSON body of PUT /tiers/{id}/places/{section_id}, e.g. {"places": 500}.
// A pointer, so a missing number is an error rather than 0, which would take every place away.
type setPlacesRequest struct {
	Places *int `json:"places"`
}

// setPlacesResponse is the JSON answer of PUT /tiers/{id}/places/{section_id}.
type setPlacesResponse struct {
	SectionID uuid.UUID `json:"section_id"`
	Places    int       `json:"places"`
	Created   int       `json:"created"`
	Deleted   int       `json:"deleted"`
}

// listPlaces handles GET /api/v1/admin/tiers/:id/places: the standing tier's places by section,
// in the layout's order, each with the section's capacity, which the event's tiers share.
func (h ticketHandler) listPlaces(c *gin.Context) {
	tierID, ok := tierID(c)
	if !ok {
		return
	}
	places, err := h.service.ListPlaces(c.Request.Context(), tierID)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := listPlacesResponse{Places: make([]tierPlacesResponse, len(places))}
	for i, p := range places {
		resp.Places[i] = tierPlacesResponse{SectionID: p.SectionID, SectionName: p.SectionName,
			Capacity: p.Capacity, Places: p.Places}
	}
	c.JSON(http.StatusOK, resp)
}

// listPlacesResponse is the JSON answer of GET /tiers/{id}/places, e.g.
//
//	{"places": [{"section_id": "...", "section_name": "Floor", "capacity": 500, "places": 300}]}
type listPlacesResponse struct {
	Places []tierPlacesResponse `json:"places"`
}

type tierPlacesResponse struct {
	SectionID   uuid.UUID `json:"section_id"`
	SectionName string    `json:"section_name"`
	Capacity    int       `json:"capacity"`
	Places      int       `json:"places"`
}
