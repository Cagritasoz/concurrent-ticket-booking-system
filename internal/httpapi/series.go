package httpapi

import (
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

// seriesHandler holds the handlers of the series routes, like hallHandler for halls. An event
// joins or leaves a series through series_id on the event routes.
type seriesHandler struct {
	service *event.SeriesService
	events  *event.EventService // lists a series' events
	logger  *slog.Logger
}

// seriesPath is where series live; the Location of a new series points into it.
const seriesPath = "/api/v1/admin/series"

// seriesID reads the :id part of a /series/:id path. An id that isn't a UUID can't name a series,
// so it is a 404; seriesID then writes that response and returns false.
func seriesID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeProblem(c, http.StatusNotFound, event.ErrSeriesNotFound.Error())
		return uuid.UUID{}, false
	}
	return id, true
}

// writeSeries sends one series with its version as the ETag.
func writeSeries(c *gin.Context, status int, s event.Series) {
	setETag(c, s.Version)
	c.JSON(status, toSeriesResponse(s))
}

// create handles POST /api/v1/admin/series. It answers 201 Created with the new series, its ETag
// and its URL in the Location header.
func (h seriesHandler) create(c *gin.Context) {
	var req seriesRequest
	if !decodeJSON(c, &req, jsonContentType) {
		return
	}
	s, err := h.service.Create(c.Request.Context(), event.SeriesInput{Name: req.Name, Description: req.Description})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.Header("Location", seriesPath+"/"+s.ID.String())
	writeSeries(c, http.StatusCreated, s)
}

// list handles GET /api/v1/admin/series?limit=20&cursor=..., one page of series by name, like
// GET /venues but without a status: a series has none.
func (h seriesHandler) list(c *gin.Context) {
	after, limit, ok := pageParams(c, event.DefaultSeriesPageSize, event.MaxSeriesPageSize, decodeSeriesCursor)
	if !ok {
		return
	}
	page, err := h.service.List(c.Request.Context(), after, limit)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	resp := seriesListResponse{Series: make([]seriesResponse, len(page.Series))} // [] when empty, not null
	for i, s := range page.Series {
		resp.Series[i] = toSeriesResponse(s)
	}
	if page.Next != nil {
		resp.NextCursor = new(encodeSeriesCursor(*page.Next))
	}
	c.JSON(http.StatusOK, resp)
}

// get handles GET /api/v1/admin/series/:id.
func (h seriesHandler) get(c *gin.Context) {
	id, ok := seriesID(c)
	if !ok {
		return
	}
	s, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeSeries(c, http.StatusOK, s)
}

// listEvents handles GET /api/v1/admin/series/:id/events?limit=20&cursor=..., one page of the
// series' events by start time, in the shape of GET /events. It lists every status at once, since
// an admin looks at the whole run, drafts included; each event carries its status.
func (h seriesHandler) listEvents(c *gin.Context) {
	id, ok := seriesID(c)
	if !ok {
		return
	}
	after, limit, ok := pageParams(c, event.DefaultEventPageSize, event.MaxEventPageSize, decodeEventCursor)
	if !ok {
		return
	}
	page, err := h.events.ListBySeries(c.Request.Context(), id, after, limit)
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, toEventListResponse(page))
}

// update handles PATCH /api/v1/admin/series/:id, a JSON Merge Patch of the version named in
// If-Match, like PATCH /halls/:id.
func (h seriesHandler) update(c *gin.Context) {
	id, ok := seriesID(c)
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
	if !decodeStrict(c, body, &seriesRequest{}) {
		return
	}
	var patch seriesPatch
	if err := json.Unmarshal(body, &patch); err != nil {
		// Can't happen for a body that passed the check above, so it would be our bug (500).
		writeServiceError(c, h.logger, fmt.Errorf("decode series patch: %w", err))
		return
	}

	s, err := h.service.Update(c.Request.Context(), id, version, func(in *event.SeriesInput) error {
		setRequired(patch.Name, &in.Name)
		setOptional(patch.Description, &in.Description)
		return nil
	})
	if err != nil {
		writeServiceError(c, h.logger, err)
		return
	}
	writeSeries(c, http.StatusOK, s)
}

// delete handles DELETE /api/v1/admin/series/:id of the version named in If-Match, and answers
// 204 No Content. Only an empty series can be deleted (409).
func (h seriesHandler) delete(c *gin.Context) {
	id, ok := seriesID(c)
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

// seriesRequest is the JSON body of POST /series; PATCH /series/{id} checks its body against it
// too.
type seriesRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
}

// seriesPatch is the JSON body of PATCH /series/{id}: any subset of a series' fields, with the
// three states of patchField (left out, null, a value).
type seriesPatch struct {
	Name        patchField[string] `json:"name"`
	Description patchField[string] `json:"description"`
}

// seriesResponse is the JSON form of a series.
type seriesResponse struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description *string   `json:"description"`
	Version     int       `json:"version"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func toSeriesResponse(s event.Series) seriesResponse {
	return seriesResponse{
		ID: s.ID, Name: s.Name, Description: s.Description, Version: s.Version,
		CreatedAt: s.CreatedAt.UTC(), UpdatedAt: s.UpdatedAt.UTC(),
	}
}

// seriesListResponse is the JSON form of one page: {"series": [...], "next_cursor": "..."}.
type seriesListResponse struct {
	Series     []seriesResponse `json:"series"`
	NextCursor *string          `json:"next_cursor"`
}

// seriesCursorJSON is what a cursor holds: the name and id of the last series of a page.
type seriesCursorJSON struct {
	Name string    `json:"name"`
	ID   uuid.UUID `json:"id"`
}

// encodeSeriesCursor turns a cursor into opaque text, like encodeVenueCursor.
func encodeSeriesCursor(cursor event.SeriesCursor) string {
	b, _ := json.Marshal(seriesCursorJSON{Name: cursor.Name, ID: cursor.ID}) // a string and a UUID always encode
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeSeriesCursor is encodeSeriesCursor in reverse.
func decodeSeriesCursor(s string) (event.SeriesCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return event.SeriesCursor{}, err
	}
	var cursor seriesCursorJSON
	if err := json.Unmarshal(b, &cursor); err != nil {
		return event.SeriesCursor{}, err
	}
	return event.SeriesCursor{Name: cursor.Name, ID: cursor.ID}, nil
}
