package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"uuid"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// ticketHandler holds the handlers that give tiers what they sell. Putting seats in a tier is
// POST /tiers/{id}/seats: it creates the seats' tickets. Taking them out is
// POST /tiers/{id}/seats/remove: it deletes them. A standing tier is given places instead:
// PUT /tiers/{id}/places/{section_id} sets how many of a standing section it has. Listing an
// event's tickets is GET /events/{id}/tickets.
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

// list handles GET /api/v1/admin/events/:id/tickets?tier_id=&section_id=&limit=100&cursor=...,
// one page of the event's tickets in the layout's order (section, row, seat), each with its tier,
// section, seat and status. Every parameter is optional: tier_id and section_id keep only that
// tier's or section's tickets, and the next page is asked for with the next_cursor of the previous
// one, sent with the same filters. Text that isn't a UUID, a number or a cursor is a 400 naming
// every such parameter at once.
func (h ticketHandler) list(c *gin.Context) {
	eventID, ok := eventID(c)
	if !ok {
		return
	}
	after, limit, problems := readPageParams(c, event.DefaultTicketPageSize, event.MaxTicketPageSize, decodeTicketCursor)
	var filter event.TicketFilter
	filter.TierID, problems = queryUUID(c, "tier_id", problems)
	filter.SectionID, problems = queryUUID(c, "section_id", problems)
	if len(problems) > 0 {
		writeValidationProblem(c, problems)
		return
	}

	page, err := h.service.ListTickets(c.Request.Context(), eventID, filter, after, limit)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := ticketListResponse{Tickets: make([]ticketResponse, len(page.Tickets))} // [] when empty, not null
	for i, t := range page.Tickets {
		resp.Tickets[i] = ticketResponse{ID: t.ID, Kind: string(t.Kind), Status: string(t.Status),
			TierID: t.TierID, TierName: t.TierName, SectionID: t.SectionID, SectionName: t.SectionName,
			SeatID: t.SeatID, RowLabel: t.RowLabel, SeatLabel: t.SeatLabel}
	}
	if page.Next != nil {
		resp.NextCursor = new(encodeTicketCursor(*page.Next))
	}
	c.JSON(http.StatusOK, resp)
}

// queryUUID reads an optional UUID query parameter: nil when it is left out, and a field error
// added to problems when it isn't a UUID.
func queryUUID(c *gin.Context, name string, problems []event.FieldError) (*uuid.UUID, []event.FieldError) {
	s := c.Query(name)
	if s == "" {
		return nil, problems
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, append(problems, event.FieldError{Field: name, Message: "must be a UUID"})
	}
	return &id, problems
}

// ticketListResponse is the JSON form of one page of tickets, e.g.
//
//	{"tickets": [{"id": "...", "kind": "seated", "status": "available", "tier_id": "...",
//	  "tier_name": "Stalls", "section_id": "...", "section_name": "Block 101", "seat_id": "...",
//	  "row_label": "A", "seat_label": "1"}], "next_cursor": "..."}
//
// A standing ticket's seat_id, row_label and seat_label are null.
type ticketListResponse struct {
	Tickets    []ticketResponse `json:"tickets"`
	NextCursor *string          `json:"next_cursor"`
}

type ticketResponse struct {
	ID          uuid.UUID  `json:"id"`
	Kind        string     `json:"kind"`
	Status      string     `json:"status"`
	TierID      uuid.UUID  `json:"tier_id"`
	TierName    string     `json:"tier_name"`
	SectionID   uuid.UUID  `json:"section_id"`
	SectionName string     `json:"section_name"`
	SeatID      *uuid.UUID `json:"seat_id"`
	RowLabel    *string    `json:"row_label"`
	SeatLabel   *string    `json:"seat_label"`
}

// ticketCursorJSON is what a cursor holds: the sort values and id of the last ticket of a page.
type ticketCursorJSON struct {
	SectionPosition int       `json:"section_position"`
	SectionName     string    `json:"section_name"`
	RowPosition     int       `json:"row_position"`
	SeatPosition    int       `json:"seat_position"`
	ID              uuid.UUID `json:"id"`
}

// encodeTicketCursor turns a cursor into opaque text, like encodeVenueCursor.
func encodeTicketCursor(cursor event.TicketCursor) string {
	b, _ := json.Marshal(ticketCursorJSON(cursor)) // numbers, a string and a UUID always encode
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeTicketCursor is encodeTicketCursor in reverse.
func decodeTicketCursor(s string) (event.TicketCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return event.TicketCursor{}, err
	}
	var cursor ticketCursorJSON
	if err := json.Unmarshal(b, &cursor); err != nil {
		return event.TicketCursor{}, err
	}
	return event.TicketCursor(cursor), nil
}
