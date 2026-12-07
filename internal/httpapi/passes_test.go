package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"
)

// These tests go through the whole stack, like the tiers' (see newVenueRouter).

// postPass creates a pass through the API and returns its URL.
func postPass(t *testing.T, router http.Handler, passesURL, body string) string {
	t.Helper()
	rec := post(t, router, passesURL, "application/json", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pass: got %d\n%s", rec.Code, rec.Body)
	}
	return passesPath + "/" + decodeMap(t, rec)["id"].(string)
}

func TestPasses_CreateGetListPatchAndDelete(t *testing.T) {
	router, _, _ := newVenueRouter(t)
	seriesID := postSeries(t, router, "Football 2027/28")
	passesURL := seriesPath + "/" + seriesID + "/passes"
	checkJSON(t, get(t, router, passesURL).Body.String(), `{"passes": []}`)

	rec := post(t, router, passesURL, "application/json", `{"name": " Season ticket ", "description": "Every home match.",
		"kind": "seated", "seat_selection": "same_seat", "currency": "TRY", "per_customer_limit": 4,
		"on_sale_at": "2027-06-01T10:00:00+03:00"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"id": "%s", "series_id": "%s", "name": "Season ticket",
		"description": "Every home match.", "kind": "seated", "seat_selection": "same_seat", "currency": "TRY",
		"per_customer_limit": 4, "on_sale_at": "2027-06-01T07:00:00Z", "status": "draft",
		"announced_at": null, "cancelled_at": null, "version": 1, "created_at": "%s", "updated_at": "%s"}`,
		body["id"], seriesID, body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := passesPath + "/" + body["id"].(string)
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}
	checkJSON(t, get(t, router, path).Body.String(), rec.Body.String())

	// A standing pass has no seat_selection; passes are listed by name.
	standing := postPass(t, router, passesURL, `{"name": "Away days", "kind": "standing", "currency": "TRY"}`)
	if got := decodeMap(t, get(t, router, standing)); got["seat_selection"] != nil || got["per_customer_limit"] != nil {
		t.Errorf("standing pass: got %v, want no seat_selection and no limit", got)
	}
	var names []string
	for _, item := range decodeMap(t, get(t, router, passesURL))["passes"].([]any) {
		names = append(names, item.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "Away days,Season ticket" {
		t.Errorf("list: got %v, want Away days, Season ticket", names)
	}

	rec = patch(t, router, path, `"1"`, `{"name": "Season 27/28", "description": null, "currency": "EUR",
		"per_customer_limit": null, "on_sale_at": null}`)
	checkETag(t, rec, `"2"`)
	got := decodeMap(t, rec)
	if rec.Code != http.StatusOK || got["name"] != "Season 27/28" || got["description"] != nil || got["currency"] != "EUR" ||
		got["per_customer_limit"] != nil || got["on_sale_at"] != nil || got["seat_selection"] != "same_seat" {
		t.Errorf("PATCH: got %d %v", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "pass not found", path))
}

func TestPasses_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	passesURL := seriesPath + "/" + postSeries(t, router, "Festival 2027") + "/passes"
	path := postPass(t, router, passesURL, `{"name": "3-day pass", "kind": "standing", "currency": "TRY"}`)
	postPass(t, router, passesURL, `{"name": "VIP pass", "kind": "standing", "currency": "TRY"}`)
	announced := postPass(t, router, passesURL, `{"name": "Early bird", "kind": "standing", "currency": "TRY"}`)
	if _, err := pool.Exec(t.Context(), `UPDATE passes SET status = 'announced', announced_at = now() WHERE id = $1`,
		strings.TrimPrefix(announced, passesPath+"/")); err != nil {
		t.Fatalf("announce: %v", err)
	}
	unknown, malformed := passesPath+"/"+uuid.New().String(), passesPath+"/not-a-uuid"
	unknownSeries := seriesPath + "/" + uuid.New().String() + "/passes"
	malformedSeries := seriesPath + "/not-a-uuid/passes"
	const currency = "must be a three-letter ISO 4217 code in capital letters, e.g. TRY"

	for _, tt := range []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"nothing set", http.MethodPost, passesURL, "", `{}`, 400,
			fieldProblems(passesURL, "name", "is required", "kind", "must be seated or standing", "currency", currency)},
		{"seated without seat_selection", http.MethodPost, passesURL, "", `{"name": "S", "kind": "seated", "currency": "TRY"}`, 400,
			fieldProblems(passesURL, "seat_selection", "is required for a seated pass: same_seat or per_event")},
		{"standing with seat_selection", http.MethodPost, passesURL, "",
			`{"name": "S", "kind": "standing", "seat_selection": "per_event", "currency": "TRY"}`, 400,
			fieldProblems(passesURL, "seat_selection", "must be left out for a standing pass: it has no seats")},
		{"a bad on_sale_at", http.MethodPost, passesURL, "",
			`{"name": "S", "kind": "standing", "currency": "TRY", "on_sale_at": "2027-06-01"}`, 400,
			fieldProblems(passesURL, "on_sale_at", "must be "+timeFormat)},
		{"an unknown field", http.MethodPost, passesURL, "", `{"status": "announced"}`, 400,
			problemJSON(400, `unknown field "status"`, passesURL)},
		{"taken name", http.MethodPost, passesURL, "", `{"name": "3-DAY PASS", "kind": "standing", "currency": "TRY"}`, 409,
			problemJSON(409, "another pass of this series already has this name", passesURL)},
		{"create in an unknown series", http.MethodPost, unknownSeries, "", `{"name": "X", "kind": "standing", "currency": "TRY"}`, 404,
			problemJSON(404, "series not found", unknownSeries)},
		{"create in a malformed series", http.MethodPost, malformedSeries, "", `{}`, 404, problemJSON(404, "series not found", malformedSeries)},
		{"list an unknown series", http.MethodGet, unknownSeries, "", "", 404, problemJSON(404, "series not found", unknownSeries)},
		{"get unknown", http.MethodGet, unknown, "", "", 404, problemJSON(404, "pass not found", unknown)},
		{"get malformed", http.MethodGet, malformed, "", "", 404, problemJSON(404, "pass not found", malformed)},
		{"kind can't change", http.MethodPatch, path, `"1"`, `{"kind": "seated"}`, 400, problemJSON(400, `unknown field "kind"`, path)},
		{"seat_selection can't change", http.MethodPatch, path, `"1"`, `{"seat_selection": "same_seat"}`, 400,
			problemJSON(400, `unknown field "seat_selection"`, path)},
		{"null name and currency", http.MethodPatch, path, `"1"`, `{"name": null, "currency": null}`, 400,
			fieldProblems(path, "name", "is required", "currency", currency)},
		{"a bad on_sale_at in PATCH", http.MethodPatch, path, `"1"`, `{"on_sale_at": "soon"}`, 400,
			fieldProblems(path, "on_sale_at", "must be "+timeFormat)},
		{"rename onto a taken name", http.MethodPatch, path, `"1"`, `{"name": "vip pass"}`, 409,
			problemJSON(409, "another pass of this series already has this name", path)},
		{"stale patch", http.MethodPatch, path, `"7"`, `{"name": "X"}`, 412, problemJSON(412, versionMismatchDetail, path)},
		{"patch unknown", http.MethodPatch, unknown, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "pass not found", unknown)},
		{"patch an announced pass", http.MethodPatch, announced, `"1"`, `{"name": "X"}`, 409,
			problemJSON(409, "pass is not a draft: once announced it changes through its lifecycle", announced)},
		{"delete an announced pass", http.MethodDelete, announced, `"1"`, "", 409,
			problemJSON(409, "pass is announced: cancel it instead", announced)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete malformed", http.MethodDelete, malformed, `"1"`, "", 404, problemJSON(404, "pass not found", malformed)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, sendIfMatch(t, router, tt.method, tt.path, tt.ifMatch, "application/json", tt.body), tt.status, tt.want)
		})
	}
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		if rec := sendIfMatch(t, router, method, path, "", "application/json", `{"name": "X"}`); rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s without If-Match: got %d, want 428", method, rec.Code)
		}
	}
}

func TestPasses_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	passesURL := seriesPath + "/" + postSeries(t, router, "Festival 2027") + "/passes"
	path := postPass(t, router, passesURL, `{"name": "3-day pass", "kind": "standing", "currency": "TRY"}`)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, passesURL, "application/json", `{"name": "X", "kind": "standing", "currency": "TRY"}`), passesURL},
		{"GET list", get(t, router, passesURL), passesURL},
		{"GET", get(t, router, path), path},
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
