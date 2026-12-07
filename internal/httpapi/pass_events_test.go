package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"
)

// These tests go through the whole stack, like the passes' (see newVenueRouter).

// seriesEventJSON is eventJSON for an event of the series.
func seriesEventJSON(layoutID uuid.UUID, seriesID, name string, day int) string {
	return strings.Replace(eventJSON(layoutID, name, day), `{`, fmt.Sprintf(`{"series_id": "%s", `, seriesID), 1)
}

// tierJSON is a request body for a tier of the kind, sold through passes in this way.
func tierJSON(name, kind, soldVia string) string {
	return fmt.Sprintf(`{"name": "%s", "kind": "%s", "sold_via": "%s"}`, name, kind, soldVia)
}

// idOf returns the last part of a URL: the id of what it names.
func idOf(url string) string { return url[strings.LastIndex(url, "/")+1:] }

func TestPassEvents_CreateGetListPatchAndDelete(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	seriesID := postSeries(t, router, "Festival 2027")
	sat := postEvent(t, router, seriesEventJSON(layout.ID, seriesID, "Saturday", 13))
	fri := postEvent(t, router, seriesEventJSON(layout.ID, seriesID, "Friday", 12))
	satQuota := idOf(postTier(t, router, eventPath(sat)+"/tiers", tierJSON("3-day pass", "standing", "pass_only")))
	satDay := idOf(postTier(t, router, eventPath(sat)+"/tiers", tierJSON("Day ticket", "standing", "shared")))
	friQuota := idOf(postTier(t, router, eventPath(fri)+"/tiers", tierJSON("3-day pass", "standing", "pass_only")))
	passURL := postPass(t, router, seriesPath+"/"+seriesID+"/passes", `{"name": "3-day pass", "kind": "standing", "currency": "TRY"}`)
	eventsURL := passURL + "/events"
	checkJSON(t, get(t, router, eventsURL).Body.String(), `{"events": []}`)

	rec := post(t, router, eventsURL, "application/json", fmt.Sprintf(`{"event_id": "%s", "tier_id": "%s"}`, sat, satQuota))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"pass_id": "%s", "event_id": "%s", "tier_id": "%s", "version": 1,
		"created_at": "%s", "updated_at": "%s"}`, idOf(passURL), sat, satQuota, body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := eventsURL + "/" + sat
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}
	checkJSON(t, get(t, router, path).Body.String(), rec.Body.String())

	// Listed by the events' start time: Friday first.
	if rec := post(t, router, eventsURL, "application/json", fmt.Sprintf(`{"event_id": "%s", "tier_id": "%s"}`, fri, friQuota)); rec.Code != http.StatusCreated {
		t.Fatalf("POST Friday: got %d\n%s", rec.Code, rec.Body)
	}
	var order []string
	for _, item := range decodeMap(t, get(t, router, eventsURL))["events"].([]any) {
		order = append(order, item.(map[string]any)["event_id"].(string))
	}
	if strings.Join(order, ",") != fri+","+sat {
		t.Errorf("list: got %v, want Friday, Saturday", order)
	}

	rec = patch(t, router, path, `"1"`, fmt.Sprintf(`{"tier_id": "%s"}`, satDay))
	checkETag(t, rec, `"2"`)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["tier_id"] != satDay {
		t.Errorf("PATCH: got %d %v", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "the pass doesn't cover this event", path))
}

func TestPassEvents_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	concert, theatre := newActiveLayout(t, router, pool), newActiveLayout(t, router, pool)
	seriesID := postSeries(t, router, "Festival 2027")
	passesURL := seriesPath + "/" + seriesID + "/passes"
	fri := postEvent(t, router, seriesEventJSON(concert.ID, seriesID, "Friday", 12))
	sat := postEvent(t, router, seriesEventJSON(concert.ID, seriesID, "Saturday", 13))
	sun := postEvent(t, router, seriesEventJSON(theatre.ID, seriesID, "Sunday", 14))
	alone := postEvent(t, router, eventJSON(concert.ID, "In no series", 15))
	cancelled := postEvent(t, router, seriesEventJSON(concert.ID, seriesID, "Cancelled", 16))
	tier := func(eventID, name, kind, soldVia string) string {
		return idOf(postTier(t, router, eventPath(eventID)+"/tiers", tierJSON(name, kind, soldVia)))
	}
	friQuota, friSingle := tier(fri, "Quota", "standing", "pass_only"), tier(fri, "Single", "standing", "single")
	satQuota, cancelledQuota := tier(sat, "Quota", "standing", "pass_only"), tier(cancelled, "Quota", "standing", "pass_only")
	satSingle := tier(sat, "Single", "standing", "single")
	// Cancelled once its tier exists: an announced or cancelled event's tiers don't change.
	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'cancelled', submitted_at = now(), confirmed_at = now(),
		announced_at = now(), cancelled_at = now() WHERE id = $1`, cancelled); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	friSeat, sunSeat := tier(fri, "Season", "seated", "pass_only"), tier(sun, "Season", "seated", "pass_only")

	passURL := postPass(t, router, passesURL, `{"name": "3-day pass", "kind": "standing", "currency": "TRY"}`)
	eventsURL := passURL + "/events"
	path := eventsURL + "/" + fri
	pair := func(eventID, tierID string) string {
		return fmt.Sprintf(`{"event_id": "%s", "tier_id": "%s"}`, eventID, tierID)
	}
	if rec := post(t, router, eventsURL, "application/json", pair(fri, friQuota)); rec.Code != http.StatusCreated {
		t.Fatalf("cover Friday: got %d\n%s", rec.Code, rec.Body)
	}
	season := postPass(t, router, passesURL, `{"name": "Season", "kind": "seated", "seat_selection": "same_seat", "currency": "TRY"}`)
	if rec := post(t, router, season+"/events", "application/json", pair(fri, friSeat)); rec.Code != http.StatusCreated {
		t.Fatalf("cover Friday with the season pass: got %d\n%s", rec.Code, rec.Body)
	}
	announced := postPass(t, router, passesURL, `{"name": "Early bird", "kind": "standing", "currency": "TRY"}`)
	if _, err := pool.Exec(t.Context(), `UPDATE passes SET status = 'announced', announced_at = now() WHERE id = $1`,
		idOf(announced)); err != nil {
		t.Fatalf("announce: %v", err)
	}
	unknownPass := passesPath + "/" + uuid.New().String() + "/events"
	notCovered := eventsURL + "/" + sat
	malformed := eventsURL + "/not-a-uuid"
	const notCoveredDetail = "the pass doesn't cover this event"

	for _, tt := range []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"nothing set", http.MethodPost, eventsURL, "", `{}`, 400,
			fieldProblems(eventsURL, "event_id", "is required", "tier_id", "is required")},
		{"an event in no series", http.MethodPost, eventsURL, "", pair(alone, friQuota), 400,
			fieldProblems(eventsURL, "event_id", "must be an event of the pass's series")},
		{"another event's tier", http.MethodPost, eventsURL, "", pair(sat, friQuota), 400,
			fieldProblems(eventsURL, "tier_id", "no tier of this event has this id")},
		{"a single tier", http.MethodPost, eventsURL, "", pair(sat, satSingle), 409,
			problemJSON(409, "tier is sold only as single tickets: make it pass_only or shared first", eventsURL)},
		{"a covered event", http.MethodPost, eventsURL, "", pair(fri, friQuota), 409,
			problemJSON(409, "the pass already covers this event: change its tier instead", eventsURL)},
		{"a cancelled event", http.MethodPost, eventsURL, "", pair(cancelled, cancelledQuota), 409,
			problemJSON(409, "event is cancelled: a pass can't cover it", eventsURL)},
		{"same_seat, another layout", http.MethodPost, season + "/events", "", pair(sun, sunSeat), 409,
			problemJSON(409, "a same_seat pass keeps one seat for every event: its events must be in one layout", season+"/events")},
		{"an announced pass", http.MethodPost, announced + "/events", "", pair(sat, satQuota), 409,
			problemJSON(409, "pass has been announced: its prices and events can't change", announced+"/events")},
		{"an unknown pass", http.MethodPost, unknownPass, "", pair(sat, satQuota), 404, problemJSON(404, "pass not found", unknownPass)},
		{"list an unknown pass", http.MethodGet, unknownPass, "", "", 404, problemJSON(404, "pass not found", unknownPass)},
		{"get not covered", http.MethodGet, notCovered, "", "", 404, problemJSON(404, notCoveredDetail, notCovered)},
		{"get malformed", http.MethodGet, malformed, "", "", 404, problemJSON(404, notCoveredDetail, malformed)},
		{"a single tier in PATCH", http.MethodPatch, path, `"1"`, fmt.Sprintf(`{"tier_id": "%s"}`, friSingle), 409,
			problemJSON(409, "tier is sold only as single tickets: make it pass_only or shared first", path)},
		{"null tier_id", http.MethodPatch, path, `"1"`, `{"tier_id": null}`, 400, fieldProblems(path, "tier_id", "is required")},
		{"event_id can't change", http.MethodPatch, path, `"1"`, `{"event_id": "x"}`, 400,
			problemJSON(400, `unknown field "event_id"`, path)},
		{"stale patch", http.MethodPatch, path, `"7"`, fmt.Sprintf(`{"tier_id": "%s"}`, friQuota), 412,
			problemJSON(412, versionMismatchDetail, path)},
		{"patch not covered", http.MethodPatch, notCovered, `"1"`, fmt.Sprintf(`{"tier_id": "%s"}`, satQuota), 404,
			problemJSON(404, notCoveredDetail, notCovered)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete not covered", http.MethodDelete, notCovered, `"1"`, "", 404, problemJSON(404, notCoveredDetail, notCovered)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, sendIfMatch(t, router, tt.method, tt.path, tt.ifMatch, "application/json", tt.body), tt.status, tt.want)
		})
	}
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		if rec := sendIfMatch(t, router, method, path, "", "application/json", `{}`); rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s without If-Match: got %d, want 428", method, rec.Code)
		}
	}
}

func TestPassEvents_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	eventsURL := newPassURL(t, router) + "/events"
	path := eventsURL + "/" + uuid.New().String()
	pool.Close() // every query now fails; Close may be called again by the cleanup

	id := uuid.New().String()
	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, eventsURL, "application/json", fmt.Sprintf(`{"event_id": "%s", "tier_id": "%s"}`, id, id)), eventsURL},
		{"GET list", get(t, router, eventsURL), eventsURL},
		{"GET", get(t, router, path), path},
		{"PATCH", patch(t, router, path, `"1"`, fmt.Sprintf(`{"tier_id": "%s"}`, id)), path},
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

// What passes block elsewhere, through the API: each refusal is a 409 that says the way out.
func TestPasses_BlockChangesElsewhere(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	concert, theatre := newActiveLayout(t, router, pool), newActiveLayout(t, router, pool)
	seriesID := postSeries(t, router, "Festival 2027")
	passesURL := seriesPath + "/" + seriesID + "/passes"
	fri := postEvent(t, router, seriesEventJSON(concert.ID, seriesID, "Friday", 12))
	quota := idOf(postTier(t, router, eventPath(fri)+"/tiers", tierJSON("Quota", "standing", "pass_only")))
	seat := idOf(postTier(t, router, eventPath(fri)+"/tiers", tierJSON("Season", "seated", "pass_only")))
	cover := func(passURL, tierID string) {
		t.Helper()
		body := fmt.Sprintf(`{"event_id": "%s", "tier_id": "%s"}`, fri, tierID)
		if rec := post(t, router, passURL+"/events", "application/json", body); rec.Code != http.StatusCreated {
			t.Fatalf("cover: got %d\n%s", rec.Code, rec.Body)
		}
	}
	standing := postPass(t, router, passesURL, `{"name": "3-day pass", "kind": "standing", "currency": "TRY"}`)
	cover(standing, quota)
	season := postPass(t, router, passesURL, `{"name": "Season", "kind": "seated", "seat_selection": "same_seat", "currency": "TRY"}`)
	cover(season, seat)
	priced := postPass(t, router, passesURL, `{"name": "Priced", "kind": "standing", "currency": "TRY"}`)
	postPassPrice(t, router, priced+"/prices", `{"name": "Adult", "amount": 130000}`)
	tierURL := tiersPath + "/" + quota
	const hasPasses = "passes cover the event: take it out of them before deleting it or changing its series or currency"

	for _, tt := range []struct {
		name, method, path, body, want string
	}{
		{"delete a covered event", http.MethodDelete, eventPath(fri), "", hasPasses},
		{"change a covered event's currency", http.MethodPatch, eventPath(fri), `{"currency": "EUR"}`, hasPasses},
		{"take a covered event out of its series", http.MethodPatch, eventPath(fri), `{"series_id": null}`, hasPasses},
		{"move an event of a same_seat pass", http.MethodPatch, eventPath(fri), fmt.Sprintf(`{"layout_id": "%s"}`, theatre.ID),
			"a same_seat pass covers the event: its events stay in one layout, so take it out of the pass before moving it"},
		{"delete a pass's tier", http.MethodDelete, tierURL, "",
			"a pass takes tickets from the tier: give the pass another tier, or take the event out of it, first"},
		{"change the currency of a pass with prices", http.MethodPatch, priced, `{"currency": "EUR"}`,
			"pass has prices: its currency can't change"},
		{"change the currency of a pass with events", http.MethodPatch, standing, `{"currency": "EUR"}`,
			"pass covers events: take them out before changing its currency"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			contentType := ""
			if tt.body != "" {
				contentType = "application/json"
			}
			checkProblem(t, sendIfMatch(t, router, tt.method, tt.path, `"1"`, contentType, tt.body), http.StatusConflict,
				problemJSON(409, tt.want, tt.path))
		})
	}
}
