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

// postTicketType creates a ticket type through the API and returns its URL.
func postTicketType(t *testing.T, router http.Handler, typesURL, body string) string {
	t.Helper()
	rec := post(t, router, typesURL, "application/json", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create ticket type: got %d\n%s", rec.Code, rec.Body)
	}
	return ticketTypesPath + "/" + decodeMap(t, rec)["id"].(string)
}

func TestTicketTypes_CreateGetListPatchAndDelete(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	eventID, tiersURL := newTierEvent(t, router, pool)
	typesURL := strings.TrimSuffix(tiersURL, "/tiers") + "/ticket-types"
	checkJSON(t, get(t, router, typesURL).Body.String(), `{"ticket_types": []}`)

	rec := post(t, router, typesURL, "application/json",
		`{"name": " Comp ", "description": "For a hold's guests.", "visibility": "admin"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"id": "%s", "event_id": "%s", "name": "Comp",
		"description": "For a hold's guests.", "visibility": "admin",
		"version": 1, "created_at": "%s", "updated_at": "%s"}`, body["id"], eventID, body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := fmt.Sprintf("%s/%s", ticketTypesPath, body["id"])
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}
	// visibility is optional; types are listed in creation order.
	adult := postTicketType(t, router, typesURL, `{"name": "Adult"}`)
	if got := decodeMap(t, get(t, router, adult))["visibility"]; got != "public" {
		t.Errorf("visibility left out: got %v, want public", got)
	}
	types := decodeMap(t, get(t, router, typesURL))["ticket_types"].([]any)
	if len(types) != 2 || types[0].(map[string]any)["name"] != "Comp" || types[1].(map[string]any)["name"] != "Adult" {
		t.Errorf("list: got %v, want Comp, Adult", types)
	}

	rec = patch(t, router, path, `"1"`, `{"description": null, "visibility": "public"}`)
	checkETag(t, rec, `"2"`)
	got := decodeMap(t, rec)
	if rec.Code != http.StatusOK || got["name"] != "Comp" || got["description"] != nil || got["visibility"] != "public" {
		t.Errorf("PATCH: got %d %v; want the name kept, the others changed", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "ticket type not found", path))
}

func TestTicketTypes_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	_, tiersURL := newTierEvent(t, router, pool)
	typesURL := strings.TrimSuffix(tiersURL, "/tiers") + "/ticket-types"
	path := postTicketType(t, router, typesURL, `{"name": "Adult"}`)
	postTicketType(t, router, typesURL, `{"name": "Student"}`)
	unknown, malformed := ticketTypesPath+"/"+uuid.New().String(), ticketTypesPath+"/not-a-uuid"
	unknownEvent := eventPath(uuid.New().String()) + "/ticket-types"
	malformedEvent := eventPath("not-a-uuid") + "/ticket-types"

	tests := []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"nothing set", http.MethodPost, typesURL, "", `{}`, 400, fieldProblems(typesURL, "name", "is required")},
		{"unknown visibility", http.MethodPost, typesURL, "", `{"name": "X", "visibility": "presale"}`, 400,
			fieldProblems(typesURL, "visibility", "must be public or admin")},
		{"unknown field", http.MethodPost, typesURL, "", `{"name": "X", "price": 100}`, 400,
			problemJSON(400, `unknown field "price"`, typesURL)},
		{"taken name", http.MethodPost, typesURL, "", `{"name": "adult"}`, 409,
			problemJSON(409, "another ticket type of this event already has this name", typesURL)},
		{"create in unknown event", http.MethodPost, unknownEvent, "", `{"name": "X"}`, 404, problemJSON(404, "event not found", unknownEvent)},
		{"create in malformed event", http.MethodPost, malformedEvent, "", `{}`, 404, problemJSON(404, "event not found", malformedEvent)},
		{"list unknown event", http.MethodGet, unknownEvent, "", "", 404, problemJSON(404, "event not found", unknownEvent)},
		{"list malformed event", http.MethodGet, malformedEvent, "", "", 404, problemJSON(404, "event not found", malformedEvent)},
		{"get unknown", http.MethodGet, unknown, "", "", 404, problemJSON(404, "ticket type not found", unknown)},
		{"get malformed", http.MethodGet, malformed, "", "", 404, problemJSON(404, "ticket type not found", malformed)},
		{"null name and visibility", http.MethodPatch, path, `"1"`, `{"name": null, "visibility": null}`, 400,
			fieldProblems(path, "name", "is required", "visibility", "must be public or admin")},
		{"event can't change", http.MethodPatch, path, `"1"`, `{"event_id": "x"}`, 400, problemJSON(400, `unknown field "event_id"`, path)},
		{"stale patch", http.MethodPatch, path, `"7"`, `{"name": "X"}`, 412, problemJSON(412, versionMismatchDetail, path)},
		{"patch onto a taken name", http.MethodPatch, path, `"1"`, `{"name": "STUDENT"}`, 409,
			problemJSON(409, "another ticket type of this event already has this name", path)},
		{"patch unknown", http.MethodPatch, unknown, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "ticket type not found", unknown)},
		{"patch malformed", http.MethodPatch, malformed, `"1"`, `{"name": "X"}`, 404, problemJSON(404, "ticket type not found", malformed)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete unknown", http.MethodDelete, unknown, `"1"`, "", 404, problemJSON(404, "ticket type not found", unknown)},
		{"delete malformed", http.MethodDelete, malformed, `"1"`, "", 404, problemJSON(404, "ticket type not found", malformed)},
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

func TestTicketTypes_LockedOnceAnnounced(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	eventID, tiersURL := newTierEvent(t, router, pool)
	typesURL := strings.TrimSuffix(tiersURL, "/tiers") + "/ticket-types"
	path := postTicketType(t, router, typesURL, `{"name": "Adult"}`)
	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
		confirmed_at = now(), announced_at = now() WHERE id = $1`, eventID); err != nil {
		t.Fatalf("announce: %v", err)
	}

	const locked = "event has been announced: its tiers, ticket types, prices and tickets can't change"
	checkProblem(t, post(t, router, typesURL, "application/json", `{"name": "Student"}`),
		http.StatusConflict, problemJSON(409, locked, typesURL))
	checkProblem(t, patch(t, router, path, `"1"`, `{"name": "X"}`), http.StatusConflict, problemJSON(409, locked, path))
	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""), http.StatusConflict, problemJSON(409, locked, path))
	if rec := get(t, router, typesURL); rec.Code != http.StatusOK {
		t.Errorf("list once announced: got %d, want 200", rec.Code)
	}
}

func TestTicketTypes_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	_, tiersURL := newTierEvent(t, router, pool)
	typesURL := strings.TrimSuffix(tiersURL, "/tiers") + "/ticket-types"
	path := postTicketType(t, router, typesURL, `{"name": "Adult"}`)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, typesURL, "application/json", `{"name": "X"}`), typesURL},
		{"GET list", get(t, router, typesURL), typesURL},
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
