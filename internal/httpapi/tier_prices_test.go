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

// These tests go through the whole stack, like the tiers' (see newVenueRouter).

// priceSetup is a draft event with a tier and a ticket type, made through the API.
type priceSetup struct {
	eventID, pricesURL  string // pricesURL lists the event's prices
	tierID, adultID     string
	tierPricesURL       string // where prices of the tier are created
	eventTicketTypesURL string
}

func newPriceSetup(t *testing.T, router http.Handler, pool *pgxpool.Pool) priceSetup {
	t.Helper()
	eventID, tiersURL := newTierEvent(t, router, pool)
	s := priceSetup{eventID: eventID, pricesURL: eventPath(eventID) + "/prices",
		eventTicketTypesURL: eventPath(eventID) + "/ticket-types"}
	s.tierID = strings.TrimPrefix(postTier(t, router, tiersURL, `{"name": "Floor", "kind": "standing"}`), tiersPath+"/")
	s.adultID = strings.TrimPrefix(postTicketType(t, router, s.eventTicketTypesURL, `{"name": "Adult"}`), ticketTypesPath+"/")
	s.tierPricesURL = tiersPath + "/" + s.tierID + "/prices"
	return s
}

// postPrice creates a price through the API and returns its URL.
func postPrice(t *testing.T, router http.Handler, tierPricesURL, ticketTypeID string, amount int64) string {
	t.Helper()
	rec := post(t, router, tierPricesURL, "application/json",
		fmt.Sprintf(`{"ticket_type_id": %q, "amount": %d}`, ticketTypeID, amount))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create price: got %d\n%s", rec.Code, rec.Body)
	}
	return rec.Header().Get("Location")
}

func TestTierPrices_CreateGetListPatchAndDelete(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	s := newPriceSetup(t, router, pool)
	checkJSON(t, get(t, router, s.pricesURL).Body.String(), `{"prices": []}`)

	rec := post(t, router, s.tierPricesURL, "application/json", fmt.Sprintf(`{"ticket_type_id": %q, "amount": 45000}`, s.adultID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: got %d\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"tier_id": %q, "ticket_type_id": %q, "event_id": %q,
		"amount": 45000, "version": 1, "created_at": "%s", "updated_at": "%s"}`,
		s.tierID, s.adultID, s.eventID, body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	path := s.tierPricesURL + "/" + s.adultID
	if got := rec.Header().Get("Location"); got != path {
		t.Errorf("Location: got %s, want %s", got, path)
	}
	checkJSON(t, get(t, router, path).Body.String(), rec.Body.String())

	student := strings.TrimPrefix(postTicketType(t, router, s.eventTicketTypesURL, `{"name": "Student"}`), ticketTypesPath+"/")
	postPrice(t, router, s.tierPricesURL, student, 0) // free
	prices := decodeMap(t, get(t, router, s.pricesURL))["prices"].([]any)
	if len(prices) != 2 || prices[0].(map[string]any)["amount"] != 45000.0 || prices[1].(map[string]any)["amount"] != 0.0 {
		t.Errorf("list: got %v, want Adult 45000, then Student 0", prices)
	}

	rec = patch(t, router, path, `"1"`, `{"amount": 50000}`)
	checkETag(t, rec, `"2"`)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["amount"] != 50000.0 {
		t.Errorf("PATCH: got %d %v; want 50000", rec.Code, got)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "price not found", path))
}

func TestTierPrices_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	s := newPriceSetup(t, router, pool)
	path := postPrice(t, router, s.tierPricesURL, s.adultID, 45000)
	other := newPriceSetup(t, router, pool)
	student := strings.TrimPrefix(postTicketType(t, router, s.eventTicketTypesURL, `{"name": "Student"}`), ticketTypesPath+"/")
	unpriced := s.tierPricesURL + "/" + student
	unknownTier := tiersPath + "/" + uuid.New().String() + "/prices"
	malformedTier := tiersPath + "/not-a-uuid/prices"
	malformedType := s.tierPricesURL + "/not-a-uuid"
	unknownEvent := eventPath(uuid.New().String()) + "/prices"
	const tooMuch = "must be between 0 and 99999999"
	const noType = "no ticket type of this event has this id"
	body := func(typeID, amount string) string {
		return fmt.Sprintf(`{"ticket_type_id": %q, "amount": %s}`, typeID, amount)
	}

	tests := []struct {
		name, method, path, ifMatch, body string
		status                            int
		want                              string
	}{
		{"no amount", http.MethodPost, s.tierPricesURL, "", fmt.Sprintf(`{"ticket_type_id": %q}`, student), 400,
			fieldProblems(s.tierPricesURL, "amount", "is required")},
		{"null amount", http.MethodPost, s.tierPricesURL, "", body(student, "null"), 400,
			fieldProblems(s.tierPricesURL, "amount", "is required")},
		{"negative amount", http.MethodPost, s.tierPricesURL, "", body(student, "-1"), 400,
			fieldProblems(s.tierPricesURL, "amount", tooMuch)},
		{"too large an amount", http.MethodPost, s.tierPricesURL, "", body(student, "100000000"), 400,
			fieldProblems(s.tierPricesURL, "amount", tooMuch)},
		{"no ticket type", http.MethodPost, s.tierPricesURL, "", `{"amount": 100}`, 400,
			fieldProblems(s.tierPricesURL, "ticket_type_id", noType)},
		{"another event's ticket type", http.MethodPost, s.tierPricesURL, "", body(other.adultID, "100"), 400,
			fieldProblems(s.tierPricesURL, "ticket_type_id", noType)},
		{"the pair has a price", http.MethodPost, s.tierPricesURL, "", body(s.adultID, "100"), 409,
			problemJSON(409, "this ticket type already has a price in this tier: change it instead", s.tierPricesURL)},
		{"create in unknown tier", http.MethodPost, unknownTier, "", body(s.adultID, "100"), 404, problemJSON(404, "tier not found", unknownTier)},
		{"create in malformed tier", http.MethodPost, malformedTier, "", `{}`, 404, problemJSON(404, "tier not found", malformedTier)},
		{"list unknown event", http.MethodGet, unknownEvent, "", "", 404, problemJSON(404, "event not found", unknownEvent)},
		{"get a type without a price", http.MethodGet, unpriced, "", "", 404, problemJSON(404, "price not found", unpriced)},
		{"get malformed", http.MethodGet, malformedType, "", "", 404, problemJSON(404, "price not found", malformedType)},
		{"null amount in patch", http.MethodPatch, path, `"1"`, `{"amount": null}`, 400, fieldProblems(path, "amount", "is required")},
		{"another field in patch", http.MethodPatch, path, `"1"`, `{"ticket_type_id": "x"}`, 400,
			problemJSON(400, `unknown field "ticket_type_id"`, path)},
		{"stale patch", http.MethodPatch, path, `"7"`, `{"amount": 1}`, 412, problemJSON(412, versionMismatchDetail, path)},
		{"patch unknown", http.MethodPatch, unpriced, `"1"`, `{"amount": 1}`, 404, problemJSON(404, "price not found", unpriced)},
		{"stale delete", http.MethodDelete, path, `"7"`, "", 412, problemJSON(412, versionMismatchDetail, path)},
		{"delete unknown", http.MethodDelete, unpriced, `"1"`, "", 404, problemJSON(404, "price not found", unpriced)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, sendIfMatch(t, router, tt.method, tt.path, tt.ifMatch, "application/json", tt.body), tt.status, tt.want)
		})
	}
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		if rec := sendIfMatch(t, router, method, path, "", "application/json", `{"amount": 1}`); rec.Code != http.StatusPreconditionRequired {
			t.Errorf("%s without If-Match: got %d, want 428", method, rec.Code)
		}
	}
	if rec := post(t, router, s.tierPricesURL, "application/json", body(student, "12.5")); rec.Code != http.StatusBadRequest {
		t.Errorf("a fractional amount: got %d, want 400\n%s", rec.Code, rec.Body)
	}
}

// An event with prices keeps its currency; once announced, its prices are locked.
func TestTierPrices_ConflictsWithCurrencyAndAnnouncing(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	s := newPriceSetup(t, router, pool)
	path := postPrice(t, router, s.tierPricesURL, s.adultID, 45000)

	event := eventPath(s.eventID)
	checkProblem(t, patch(t, router, event, `"1"`, `{"currency": "EUR"}`), http.StatusConflict,
		problemJSON(409, "event has prices: its currency can't change", event))

	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
		confirmed_at = now(), announced_at = now() WHERE id = $1`, s.eventID); err != nil {
		t.Fatalf("announce: %v", err)
	}
	const locked = "event has been announced: its tiers, ticket types, prices and tickets can't change"
	checkProblem(t, post(t, router, s.tierPricesURL, "application/json", `{"ticket_type_id": "`+s.adultID+`", "amount": 1}`),
		http.StatusConflict, problemJSON(409, locked, s.tierPricesURL))
	checkProblem(t, patch(t, router, path, `"1"`, `{"amount": 1}`), http.StatusConflict, problemJSON(409, locked, path))
	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""), http.StatusConflict, problemJSON(409, locked, path))
	if rec := get(t, router, s.pricesURL); rec.Code != http.StatusOK {
		t.Errorf("list once announced: got %d, want 200", rec.Code)
	}
}

func TestTierPrices_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	s := newPriceSetup(t, router, pool)
	path := postPrice(t, router, s.tierPricesURL, s.adultID, 45000)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, tt := range []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, s.tierPricesURL, "application/json", `{"ticket_type_id": "`+s.adultID+`", "amount": 1}`), s.tierPricesURL},
		{"GET list", get(t, router, s.pricesURL), s.pricesURL},
		{"GET", get(t, router, path), path},
		{"PATCH", patch(t, router, path, `"1"`, `{"amount": 1}`), path},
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

func TestTiers_SoldViaConflicts(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	s := newPriceSetup(t, router, pool)
	tier := tiersPath + "/" + s.tierID
	price := postPrice(t, router, s.tierPricesURL, s.adultID, 50000)

	// A tier with prices can't be sold only through passes.
	checkProblem(t, patch(t, router, tier, `"1"`, `{"sold_via": "pass_only"}`), http.StatusConflict,
		problemJSON(409, "tier has prices: delete them before selling it only through passes", tier))
	if rec := sendIfMatch(t, router, http.MethodDelete, price, `"1"`, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete price: got %d\n%s", rec.Code, rec.Body)
	}
	if rec := patch(t, router, tier, `"1"`, `{"sold_via": "pass_only"}`); rec.Code != http.StatusOK {
		t.Fatalf("pass_only: got %d\n%s", rec.Code, rec.Body)
	}
	// And a pass_only tier can't be priced.
	checkProblem(t, post(t, router, s.tierPricesURL, "application/json", fmt.Sprintf(`{"ticket_type_id": %q, "amount": 1}`, s.adultID)),
		http.StatusConflict, problemJSON(409, "tier is sold only through passes: the pass's price applies, it has none of its own", s.tierPricesURL))

	// A pass uses the tier (plain SQL until passes are built): it can't go back to single.
	if _, err := pool.Exec(t.Context(), `
		WITH s AS (INSERT INTO event_series (name) VALUES ('Duman 2027') RETURNING id),
		     e AS (UPDATE events SET series_id = (SELECT id FROM s) WHERE id = $1 RETURNING series_id, currency),
		     pass AS (INSERT INTO passes (series_id, name, kind, currency)
		              SELECT series_id, 'Tour pass', 'standing', currency FROM e RETURNING id, series_id, currency)
		INSERT INTO pass_events (pass_id, event_id, tier_id, series_id, currency, kind, tier_sold_via)
		SELECT pass.id, $1, $2, pass.series_id, pass.currency, 'standing', 'pass_only' FROM pass`, s.eventID, s.tierID); err != nil {
		t.Fatalf("insert a pass: %v", err)
	}
	checkProblem(t, patch(t, router, tier, `"2"`, `{"sold_via": "single"}`), http.StatusConflict,
		problemJSON(409, "a pass uses the tier: it can't go back to single", tier))
}
