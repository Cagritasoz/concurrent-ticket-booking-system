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

// newPassURL creates a series with a standing pass and returns the pass's URL.
func newPassURL(t *testing.T, router http.Handler) string {
	t.Helper()
	passesURL := seriesPath + "/" + postSeries(t, router, "Festival 2027") + "/passes"
	return postPass(t, router, passesURL, `{"name": "3-day pass", "kind": "standing", "currency": "TRY"}`)
}

// postPassPrice creates a price option through the API and returns its URL.
func postPassPrice(t *testing.T, router http.Handler, pricesURL, body string) string {
	t.Helper()
	rec := post(t, router, pricesURL, "application/json", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pass price: got %d\n%s", rec.Code, rec.Body)
	}
	return passPricesPath + "/" + decodeMap(t, rec)["id"].(string)
}

func TestPassPrices_CreateGetListPatchAndDelete(t *testing.T) {
	router, _, _ := newVenueRouter(t)
	passURL := newPassURL(t, router)
	pricesURL := passURL + "/prices"
	checkJSON(t, get(t, router, pricesURL).Body.String(), `{"prices": []}`)

	rec := post(t, router, pricesURL, "application/json", `{"name": " Adult ", "description": "Over 18.", "amount": 130000}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"id": "%s", "pass_id": "%s", "name": "Adult",
		"description": "Over 18.", "amount": 130000, "visibility": "public", "version": 1,
		"created_at": "%s", "updated_at": "%s"}`,
		body["id"], strings.TrimPrefix(passURL, passesPath+"/"), body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := passPricesPath + "/" + body["id"].(string)
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}
	checkJSON(t, get(t, router, path).Body.String(), rec.Body.String())

	// A free, admin-only option; options are listed in creation order.
	postPassPrice(t, router, pricesURL, `{"name": "Access (staff)", "amount": 0, "visibility": "admin"}`)
	var names []string
	for _, item := range decodeMap(t, get(t, router, pricesURL))["prices"].([]any) {
		names = append(names, item.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "Adult,Access (staff)" {
		t.Errorf("list: got %v, want Adult, Access (staff)", names)
	}

	rec = patch(t, router, path, `"1"`, `{"name": "Adult (early)", "description": null, "amount": 110000, "visibility": "admin"}`)
	checkETag(t, rec, `"2"`)
	got := decodeMap(t, rec)
	if rec.Code != http.StatusOK || got["name"] != "Adult (early)" || got["description"] != nil ||
		got["amount"] != float64(110000) || got["visibility"] != "admin" {
		t.Errorf("PATCH: got %d %v", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "pass price not found", path))
}

func TestPassPrices_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	passURL := newPassURL(t, router)
	pricesURL := passURL + "/prices"
	path := postPassPrice(t, router, pricesURL, `{"name": "Adult", "amount": 130000}`)
	postPassPrice(t, router, pricesURL, `{"name": "Student", "amount": 90000}`)
	announcedURL := seriesPath + "/" + postSeries(t, router, "Other") + "/passes"
	announced := postPass(t, router, announcedURL, `{"name": "Early bird", "kind": "standing", "currency": "TRY"}`)
	announcedPrice := postPassPrice(t, router, announced+"/prices", `{"name": "Adult", "amount": 1}`)
	if _, err := pool.Exec(t.Context(), `UPDATE passes SET status = 'announced', announced_at = now() WHERE id = $1`,
		strings.TrimPrefix(announced, passesPath+"/")); err != nil {
		t.Fatalf("announce: %v", err)
	}
	unknown, malformed := passPricesPath+"/"+uuid.New().String(), passPricesPath+"/not-a-uuid"
	unknownPass := passesPath + "/" + uuid.New().String() + "/prices"
	const locked = "pass has been announced: its prices and events can't change"
	const taken = "another price of this pass already has this name"

	for _, tt := range []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"nothing set", http.MethodPost, pricesURL, "", `{}`, 400,
			fieldProblems(pricesURL, "name", "is required", "amount", "is required")},
		{"a bad amount and visibility", http.MethodPost, pricesURL, "", `{"name": "S", "amount": -1, "visibility": "all"}`, 400,
			fieldProblems(pricesURL, "amount", "must be between 0 and 99999999", "visibility", "must be public or admin")},
		{"an unknown field", http.MethodPost, pricesURL, "", `{"price": 1}`, 400,
			problemJSON(400, `unknown field "price"`, pricesURL)},
		{"taken name", http.MethodPost, pricesURL, "", `{"name": "ADULT", "amount": 1}`, 409, problemJSON(409, taken, pricesURL)},
		{"create in an unknown pass", http.MethodPost, unknownPass, "", `{"name": "X", "amount": 1}`, 404,
			problemJSON(404, "pass not found", unknownPass)},
		{"list an unknown pass", http.MethodGet, unknownPass, "", "", 404, problemJSON(404, "pass not found", unknownPass)},
		{"create in an announced pass", http.MethodPost, announced + "/prices", "", `{"name": "Child", "amount": 1}`, 409,
			problemJSON(409, locked, announced+"/prices")},
		{"get unknown", http.MethodGet, unknown, "", "", 404, problemJSON(404, "pass price not found", unknown)},
		{"get malformed", http.MethodGet, malformed, "", "", 404, problemJSON(404, "pass price not found", malformed)},
		{"null name, amount and visibility", http.MethodPatch, path, `"1"`, `{"name": null, "amount": null, "visibility": null}`, 400,
			fieldProblems(path, "name", "is required", "amount", "is required", "visibility", "must be public or admin")},
		{"pass_id can't change", http.MethodPatch, path, `"1"`, `{"pass_id": "x"}`, 400,
			problemJSON(400, `unknown field "pass_id"`, path)},
		{"rename onto a taken name", http.MethodPatch, path, `"1"`, `{"name": "student"}`, 409, problemJSON(409, taken, path)},
		{"stale patch", http.MethodPatch, path, `"7"`, `{"name": "X"}`, 412, problemJSON(412, versionMismatchDetail, path)},
		{"patch unknown", http.MethodPatch, unknown, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "pass price not found", unknown)},
		{"patch in an announced pass", http.MethodPatch, announcedPrice, `"1"`, `{"amount": 2}`, 409,
			problemJSON(409, locked, announcedPrice)},
		{"delete in an announced pass", http.MethodDelete, announcedPrice, `"1"`, "", 409, problemJSON(409, locked, announcedPrice)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete malformed", http.MethodDelete, malformed, `"1"`, "", 404, problemJSON(404, "pass price not found", malformed)},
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

func TestPassPrices_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	pricesURL := newPassURL(t, router) + "/prices"
	path := postPassPrice(t, router, pricesURL, `{"name": "Adult", "amount": 130000}`)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, pricesURL, "application/json", `{"name": "X", "amount": 1}`), pricesURL},
		{"GET list", get(t, router, pricesURL), pricesURL},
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
