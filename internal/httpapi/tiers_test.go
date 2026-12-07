package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests go through the whole stack, like the events' (see newVenueRouter).

// newTierEvent stores a draft event and returns its id and the URL of its tiers.
func newTierEvent(t *testing.T, router http.Handler, pool *pgxpool.Pool) (id, tiersURL string) {
	t.Helper()
	id = postEvent(t, router, eventJSON(newActiveLayout(t, router, pool).ID, "Duman", 14))
	return id, eventPath(id) + "/tiers"
}

// postTier creates a tier through the API and returns its URL.
func postTier(t *testing.T, router http.Handler, tiersURL, body string) string {
	t.Helper()
	rec := post(t, router, tiersURL, "application/json", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tier: got %d\n%s", rec.Code, rec.Body)
	}
	return tiersPath + "/" + decodeMap(t, rec)["id"].(string)
}

func TestTiers_CreateGetListPatchAndDelete(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	eventID, tiersURL := newTierEvent(t, router, pool)
	checkJSON(t, get(t, router, tiersURL).Body.String(), `{"tiers": []}`)

	rec := post(t, router, tiersURL, "application/json",
		`{"name": " Boxes ", "description": "With a drink.", "kind": "seated", "per_customer_limit": 2, "sold_as": "section"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"id": "%s", "event_id": "%s", "name": "Boxes",
		"description": "With a drink.", "kind": "seated", "per_customer_limit": 2, "sold_as": "section",
		"sold_via": "single", "version": 1, "created_at": "%s", "updated_at": "%s"}`, body["id"], eventID, body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := fmt.Sprintf("%s/%s", tiersPath, body["id"])
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}
	// sold_as and sold_via are optional; tiers are listed in creation order.
	floor := postTier(t, router, tiersURL, `{"name": "A floor", "kind": "standing"}`)
	if got := decodeMap(t, get(t, router, floor)); got["sold_as"] != "seat" || got["sold_via"] != "single" {
		t.Errorf("sold_as and sold_via left out: got %v and %v, want seat and single", got["sold_as"], got["sold_via"])
	}
	tiers := decodeMap(t, get(t, router, tiersURL))["tiers"].([]any)
	if len(tiers) != 2 || tiers[0].(map[string]any)["name"] != "Boxes" || tiers[1].(map[string]any)["name"] != "A floor" {
		t.Errorf("list: got %v, want Boxes, A floor", tiers)
	}

	rec = patch(t, router, path, `"1"`, `{"description": null, "per_customer_limit": null, "sold_as": "seat", "sold_via": "shared"}`)
	checkETag(t, rec, `"2"`)
	got := decodeMap(t, rec)
	if rec.Code != http.StatusOK || got["name"] != "Boxes" || got["description"] != nil ||
		got["per_customer_limit"] != nil || got["sold_as"] != "seat" || got["sold_via"] != "shared" {
		t.Errorf("PATCH: got %d %v; want the name kept, the others changed", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "tier not found", path))
}

func TestTiers_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	_, tiersURL := newTierEvent(t, router, pool)
	path := postTier(t, router, tiersURL, `{"name": "Floor", "kind": "standing"}`)
	postTier(t, router, tiersURL, `{"name": "VIP", "kind": "seated"}`)
	unknown, malformed := tiersPath+"/"+uuid.New().String(), tiersPath+"/not-a-uuid"
	unknownEvent, malformedEvent := eventPath(uuid.New().String())+"/tiers", eventPath("not-a-uuid")+"/tiers"

	tests := []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"nothing set", http.MethodPost, tiersURL, "", `{}`, 400,
			fieldProblems(tiersURL, "name", "is required", "kind", "must be seated or standing")},
		{"unknown sold_via", http.MethodPost, tiersURL, "", `{"name": "X", "kind": "seated", "sold_via": "both"}`, 400,
			fieldProblems(tiersURL, "sold_via", "must be single, pass_only or shared")},
		{"whole sections through passes", http.MethodPost, tiersURL, "", `{"name": "X", "kind": "seated", "sold_as": "section", "sold_via": "shared"}`, 400,
			fieldProblems(tiersURL, "sold_via", "must be single for a tier sold as whole sections: a pass would split them")},
		{"empty sold_as", http.MethodPost, tiersURL, "", `{"name": "X", "kind": "seated", "sold_as": ""}`, 400,
			fieldProblems(tiersURL, "sold_as", "must be seat or section")},
		{"taken name", http.MethodPost, tiersURL, "", `{"name": "floor", "kind": "seated"}`, 409,
			problemJSON(409, "another tier of this event already has this name", tiersURL)},
		{"create in unknown event", http.MethodPost, unknownEvent, "", `{"name": "X", "kind": "seated"}`, 404, problemJSON(404, "event not found", unknownEvent)},
		{"create in malformed event", http.MethodPost, malformedEvent, "", `{}`, 404, problemJSON(404, "event not found", malformedEvent)},
		{"list unknown event", http.MethodGet, unknownEvent, "", "", 404, problemJSON(404, "event not found", unknownEvent)},
		{"list malformed event", http.MethodGet, malformedEvent, "", "", 404, problemJSON(404, "event not found", malformedEvent)},
		{"get malformed", http.MethodGet, malformed, "", "", 404, problemJSON(404, "tier not found", malformed)},
		{"null name, sold_as and sold_via", http.MethodPatch, path, `"1"`, `{"name": null, "sold_as": null, "sold_via": null}`, 400,
			fieldProblems(path, "name", "is required", "sold_as", "must be seat or section", "sold_via", "must be single, pass_only or shared")},
		{"kind can't change", http.MethodPatch, path, `"1"`, `{"kind": "seated"}`, 400, problemJSON(400, `unknown field "kind"`, path)},
		{"stale patch", http.MethodPatch, path, `"7"`, `{"name": "X"}`, 412, problemJSON(412, versionMismatchDetail, path)},
		{"patch onto a taken name", http.MethodPatch, path, `"1"`, `{"name": "vip"}`, 409,
			problemJSON(409, "another tier of this event already has this name", path)},
		{"patch unknown", http.MethodPatch, unknown, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "tier not found", unknown)},
		{"patch malformed", http.MethodPatch, malformed, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "tier not found", malformed)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete malformed", http.MethodDelete, malformed, `"1"`, "", 404, problemJSON(404, "tier not found", malformed)},
	}
	for _, tt := range tests {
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

func TestTiers_ConflictsWithTicketsAndAnnouncing(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	eventID, tiersURL := newTierEvent(t, router, pool)
	path := postTier(t, router, tiersURL, `{"name": "Floor", "kind": "standing"}`)
	if _, err := pool.Exec(t.Context(), `INSERT INTO tickets (event_id, tier_id, kind, section_id)
		SELECT e.id, $2, 'standing', s.id FROM events e JOIN sections s ON s.layout_id = e.layout_id WHERE e.id = $1`,
		eventID, strings.TrimPrefix(path, tiersPath+"/")); err != nil {
		t.Fatalf("insert ticket: %v", err)
	}
	checkProblem(t, patch(t, router, path, `"1"`, `{"sold_as": "section"}`), http.StatusConflict,
		problemJSON(409, "tier has tickets: sold_as can't change", path))

	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
		confirmed_at = now(), announced_at = now() WHERE id = $1`, eventID); err != nil {
		t.Fatalf("announce: %v", err)
	}
	const locked = "event has been announced: its tiers, ticket types, prices and tickets can't change"
	checkProblem(t, post(t, router, tiersURL, "application/json", `{"name": "X", "kind": "seated"}`),
		http.StatusConflict, problemJSON(409, locked, tiersURL))
	checkProblem(t, patch(t, router, path, `"1"`, `{"name": "X"}`), http.StatusConflict, problemJSON(409, locked, path))
	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""), http.StatusConflict, problemJSON(409, locked, path))
}

func TestTiers_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	_, tiersURL := newTierEvent(t, router, pool)
	path := postTier(t, router, tiersURL, `{"name": "Floor", "kind": "standing"}`)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, tiersURL, "application/json", `{"name": "X", "kind": "seated"}`), tiersURL},
		{"GET list", get(t, router, tiersURL), tiersURL},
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
