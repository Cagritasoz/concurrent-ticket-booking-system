package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"
)

// These tests go through the whole stack, like the events' (see newVenueRouter).

// postSeries creates a series through the API and returns its id.
func postSeries(t *testing.T, router http.Handler, name string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name}) // a map of strings always encodes
	rec := post(t, router, seriesPath, "application/json", string(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create series: got %d\n%s", rec.Code, rec.Body)
	}
	return decodeMap(t, rec)["id"].(string)
}

// pagedNames follows next_cursor through a list and returns every item's name, in order.
func pagedNames(t *testing.T, router http.Handler, path, key string) string {
	t.Helper()
	var names []string
	next := path + "?limit=2"
	for range 10 {
		rec := get(t, router, next)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d\n%s", next, rec.Code, rec.Body)
		}
		page := decodeMap(t, rec)
		for _, item := range page[key].([]any) {
			names = append(names, item.(map[string]any)["name"].(string))
		}
		if page["next_cursor"] == nil {
			break
		}
		next = path + "?limit=2&cursor=" + page["next_cursor"].(string)
	}
	return strings.Join(names, ",")
}

func TestSeries_CreateGetPatchAndDelete(t *testing.T) {
	router, _, _ := newVenueRouter(t)

	rec := post(t, router, seriesPath, "application/json", `{"name": " Hamlet ", "description": "The 2027 run."}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"id": "%s", "name": "Hamlet", "description": "The 2027 run.",
		"version": 1, "created_at": "%s", "updated_at": "%s"}`, body["id"], body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := fmt.Sprintf("%s/%s", seriesPath, body["id"])
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}

	rec = get(t, router, path)
	checkETag(t, rec, `"1"`)
	if decodeMap(t, rec)["name"] != "Hamlet" {
		t.Errorf("GET: got %s", rec.Body)
	}
	rec = patch(t, router, path, `"1"`, `{"description": null}`)
	checkETag(t, rec, `"2"`)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["name"] != "Hamlet" || got["description"] != nil {
		t.Errorf("PATCH: got %d %v; want the name kept, no description", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "series not found", path))
}

func TestSeries_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postSeries(t, router, "Hamlet")
	path := seriesPath + "/" + id
	postEvent(t, router, strings.Replace(eventJSON(layout.ID, "Opening night", 14), "{", fmt.Sprintf(`{"series_id": "%s",`, id), 1))
	withPass := postSeries(t, router, "Festival")
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO passes (series_id, name, kind, currency) VALUES ($1, 'Weekend', 'standing', 'TRY')`, withPass); err != nil {
		t.Fatalf("insert pass: %v", err)
	}
	passPath := seriesPath + "/" + withPass
	unknown, malformed := seriesPath+"/"+uuid.New().String(), seriesPath+"/not-a-uuid"

	tests := []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"no name", http.MethodPost, seriesPath, "", `{}`, 400, fieldProblems(seriesPath, "name", "is required")},
		{"unknown field", http.MethodPost, seriesPath, "", `{"status": "x"}`, 400, problemJSON(400, `unknown field "status"`, seriesPath)},
		{"null name", http.MethodPatch, path, `"1"`, `{"name": null}`, 400, fieldProblems(path, "name", "is required")},
		{"unknown field in a patch", http.MethodPatch, path, `"1"`, `{"x": 1}`, 400, problemJSON(400, `unknown field "x"`, path)},
		{"stale patch", http.MethodPatch, path, `"7"`, `{"name": "X"}`, 412, problemJSON(412, versionMismatchDetail, path)},
		{"patch unknown", http.MethodPatch, unknown, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "series not found", unknown)},
		{"patch malformed id", http.MethodPatch, malformed, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "series not found", malformed)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete malformed id", http.MethodDelete, malformed, `"1"`, "", 404, problemJSON(404, "series not found", malformed)},
		{"delete with events", http.MethodDelete, path, `"1"`, "", 409,
			problemJSON(409, "series has events: only an empty series can be deleted", path)},
		{"delete with passes", http.MethodDelete, passPath, `"1"`, "", 409,
			problemJSON(409, "series has passes: only an empty series can be deleted", passPath)},
		{"get malformed id", http.MethodGet, malformed, "", "", 404, problemJSON(404, "series not found", malformed)},
		{"events of unknown", http.MethodGet, unknown + "/events", "", "", 404, problemJSON(404, "series not found", unknown+"/events")},
		{"events of malformed", http.MethodGet, malformed + "/events", "", "", 404, problemJSON(404, "series not found", malformed+"/events")},
		{"bad page of series", http.MethodGet, seriesPath + "?limit=x&cursor=!", "", "", 400, fieldProblems(seriesPath,
			"limit", "must be a whole number between 1 and 100", "cursor", "must be the next_cursor of a previous page")},
		{"cursor that isn't JSON", http.MethodGet, seriesPath + "?cursor=YQ", "", "", 400, fieldProblems(seriesPath,
			"cursor", "must be the next_cursor of a previous page")},
		{"limit out of range", http.MethodGet, seriesPath + "?limit=101", "", "", 400, fieldProblems(seriesPath, "limit", "must be between 1 and 100")},
		{"bad page of events", http.MethodGet, path + "/events?limit=x&cursor=!", "", "", 400, fieldProblems(path+"/events",
			"limit", "must be a whole number between 1 and 100", "cursor", "must be the next_cursor of a previous page")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := sendIfMatch(t, router, tt.method, tt.path, tt.ifMatch, "application/json", tt.body)
			checkProblem(t, rec, tt.status, tt.want)
		})
	}
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		if rec := sendIfMatch(t, router, method, path, "", "application/json", `{"name": "X"}`); rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s without If-Match: got %d, want 428", method, rec.Code)
		}
	}
}

func TestSeries_Lists(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	checkJSON(t, get(t, router, seriesPath).Body.String(), `{"series": [], "next_cursor": null}`)
	layout := newActiveLayout(t, router, pool)
	id := postSeries(t, router, "Macbeth")
	postSeries(t, router, "hamlet")
	postSeries(t, router, "Amadeus")
	if got, want := pagedNames(t, router, seriesPath, "series"), "Amadeus,hamlet,Macbeth"; got != want {
		t.Errorf("series: got %s, want %s", got, want)
	}

	path := seriesPath + "/" + id + "/events"
	checkJSON(t, get(t, router, path).Body.String(), `{"events": [], "next_cursor": null}`)
	for i, name := range []string{"third", "first", "second"} {
		day := []int{20, 10, 15}[i]
		postEvent(t, router, strings.Replace(eventJSON(layout.ID, name, day), "{", fmt.Sprintf(`{"series_id": "%s",`, id), 1))
	}
	postEvent(t, router, eventJSON(layout.ID, "no series", 12))
	if got, want := pagedNames(t, router, path, "events"), "first,second,third"; got != want {
		t.Errorf("events: got %s, want %s", got, want)
	}
}

// PATCH's three states: left out keeps the series, null leaves it, an id joins it.
func TestEvent_JoinsAndLeavesASeries(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	series := postSeries(t, router, "Hamlet")
	path := eventPath(postEvent(t, router, eventJSON(layout.ID, "Opening night", 14)))

	for i, step := range []struct {
		body string
		want any
	}{
		{fmt.Sprintf(`{"series_id": "%s"}`, series), series},
		{`{"name": "Premiere"}`, series},
		{`{"series_id": null}`, nil},
	} {
		rec := patch(t, router, path, fmt.Sprintf(`"%d"`, i+1), step.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s: got %d\n%s", step.body, rec.Code, rec.Body)
		}
		if got := decodeMap(t, rec)["series_id"]; got != step.want {
			t.Errorf("PATCH %s: series_id %v, want %v", step.body, got, step.want)
		}
	}

	unknown := fmt.Sprintf(`"series_id": "%s"`, uuid.New())
	checkProblem(t, patch(t, router, path, `"4"`, "{"+unknown+"}"), http.StatusBadRequest,
		fieldProblems(path, "series_id", "no series has this id"))
	checkProblem(t, post(t, router, eventsPath, "application/json",
		strings.Replace(eventJSON(layout.ID, "X", 20), "{", "{"+unknown+",", 1)), http.StatusBadRequest,
		fieldProblems(eventsPath, "series_id", "no series has this id"))
	if rec := patch(t, router, path, `"4"`, `{"series_id": "x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("a series_id that isn't a UUID: got %d, want 400\n%s", rec.Code, rec.Body)
	}
}

func TestSeries_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	path := seriesPath + "/" + postSeries(t, router, "Hamlet")
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, seriesPath, "application/json", `{"name": "X"}`), seriesPath},
		{"GET list", get(t, router, seriesPath), seriesPath},
		{"GET", get(t, router, path), path},
		{"GET events", get(t, router, path+"/events"), path + "/events"},
		{"PATCH", patch(t, router, path, `"1"`, `{"name": "X"}`), path},
		{"DELETE", sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""), path},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, tt.rec, http.StatusInternalServerError, fmt.Sprintf(`{
				"type": "about:blank", "title": "Internal Server Error", "status": 500, "instance": %q
			}`, tt.instance))
		})
	}
	if !strings.Contains(logs.String(), "request failed") {
		t.Errorf("the error isn't logged:\n%s", logs.String())
	}
}
