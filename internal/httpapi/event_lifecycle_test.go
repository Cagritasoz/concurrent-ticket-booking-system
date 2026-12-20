package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The event lifecycle through the API (M1 step 10): each step is a POST without a body to
// /events/{id}/{action}, with If-Match, answered with the event as stored and its new ETag.

// eventStep sends a lifecycle step with If-Match.
func eventStep(t *testing.T, router http.Handler, id, action, ifMatch string) *httptest.ResponseRecorder {
	t.Helper()
	return sendIfMatch(t, router, http.MethodPost, eventPath(id)+"/"+action, ifMatch, "", "")
}

func TestSubmitAndWithdrawEvent(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))

	rec := eventStep(t, router, id, "submit", `"1"`)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"2"`)
	if got := decodeMap(t, rec); got["status"] != "submitted" || got["submitted_at"] == nil {
		t.Errorf("submit: got %v; want submitted with submitted_at", got)
	}

	rec = eventStep(t, router, id, "withdraw", `"2"`)
	if rec.Code != http.StatusOK {
		t.Fatalf("withdraw: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"3"`)
	if got := decodeMap(t, rec); got["status"] != "draft" || got["submitted_at"] != nil {
		t.Errorf("withdraw: got %v; want a draft without submitted_at", got)
	}
}

func TestEventSteps_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	held := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	if rec := eventStep(t, router, held, "submit", `"1"`); rec.Code != http.StatusOK {
		t.Fatalf("submit: got %d\n%s", rec.Code, rec.Body)
	}
	sameEvening := postEvent(t, router, eventJSON(layout.ID, "Cem Adrian", 14))
	draft := postEvent(t, router, eventJSON(layout.ID, "Draft", 20))
	unknown := "0193a1c2-0000-7000-8000-000000000000"
	path := func(id, action string) string { return eventPath(id) + "/" + action }

	for _, tt := range []struct {
		name, id, action, ifMatch string
		status                    int
		detail                    string
	}{
		{"submit a held evening", sameEvening, "submit", `"1"`, http.StatusConflict,
			"another event holds the hall at this time: choose another time, or withdraw that event"},
		{"submit twice", held, "submit", `"2"`, http.StatusConflict, "can't submit an event with status submitted"},
		{"withdraw a draft", draft, "withdraw", `"1"`, http.StatusConflict, "can't withdraw an event with status draft"},
		{"stale version", draft, "submit", `"5"`, http.StatusPreconditionFailed, versionMismatchDetail},
		{"unknown event", unknown, "withdraw", `"1"`, http.StatusNotFound, "event not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, eventStep(t, router, tt.id, tt.action, tt.ifMatch), tt.status,
				problemJSON(tt.status, tt.detail, path(tt.id, tt.action)))
		})
	}
	if rec := eventStep(t, router, draft, "submit", ""); rec.Code != http.StatusPreconditionRequired {
		t.Errorf("without If-Match: got %d, want 428", rec.Code)
	}

	// An event whose start has passed.
	if _, err := pool.Exec(t.Context(), `UPDATE events SET starts_at = '2025-05-01T20:00:00Z',
		ends_at = '2025-05-01T23:00:00Z' WHERE id = $1`, draft); err != nil {
		t.Fatalf("move to the past: %v", err)
	}
	checkProblem(t, eventStep(t, router, draft, "submit", `"1"`), http.StatusConflict,
		problemJSON(409, "event has started: a date that has passed can't be submitted, confirmed, announced or rescheduled", path(draft, "submit")))
}

func TestConfirmAndDeclineEvent(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	confirmed := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	declined := postEvent(t, router, eventJSON(layout.ID, "Cem Adrian", 15))
	for _, id := range []string{confirmed, declined} {
		if rec := eventStep(t, router, id, "submit", `"1"`); rec.Code != http.StatusOK {
			t.Fatalf("submit: got %d\n%s", rec.Code, rec.Body)
		}
	}

	rec := eventStep(t, router, confirmed, "confirm", `"2"`)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"3"`)
	if got := decodeMap(t, rec); got["status"] != "confirmed" || got["confirmed_at"] == nil {
		t.Errorf("confirm: got %v; want confirmed with confirmed_at", got)
	}

	rec = sendIfMatch(t, router, http.MethodPost, eventPath(declined)+"/decline", `"2"`, "application/json",
		`{"reason": "The hall is booked for maintenance"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("decline: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"3"`)
	if got := decodeMap(t, rec); got["status"] != "draft" || got["decline_reason"] != "The hall is booked for maintenance" {
		t.Errorf("decline: got %v; want a draft with the reason", got)
	}
}

func TestDeclineEvent_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	path := eventPath(id) + "/decline"
	decline := func(contentType, body string) *httptest.ResponseRecorder {
		return sendIfMatch(t, router, http.MethodPost, path, `"1"`, contentType, body)
	}

	checkProblem(t, decline("application/json", `{}`), http.StatusBadRequest, fieldProblems(path, "reason", "is required"))
	checkProblem(t, decline("application/json", `{"reason": "No", "status": "draft"}`), http.StatusBadRequest,
		problemJSON(400, `unknown field "status"`, path))
	if rec := decline("text/plain", `{"reason": "No"}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain body: got %d, want 415", rec.Code)
	}
	checkProblem(t, decline("application/json", `{"reason": "No"}`), http.StatusConflict,
		problemJSON(409, "can't decline an event with status draft", path))
	checkProblem(t, eventStep(t, router, id, "confirm", `"1"`), http.StatusConflict,
		problemJSON(409, "can't confirm an event with status draft", eventPath(id)+"/confirm"))
}

func TestAnnounceEvent(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	tierURL := postTier(t, router, eventPath(id)+"/tiers", `{"name": "Floor", "kind": "standing"}`)
	for i, action := range []string{"submit", "confirm"} {
		if rec := eventStep(t, router, id, action, fmt.Sprintf(`"%d"`, i+1)); rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d\n%s", action, rec.Code, rec.Body)
		}
	}
	path := eventPath(id) + "/announce"

	checkProblem(t, eventStep(t, router, id, "announce", `"3"`), http.StatusConflict,
		problemJSON(409, "event isn't ready to announce: no tickets: give its tiers seats or places; tiers without a price: Floor", path))

	adultID := idOf(postTicketType(t, router, eventPath(id)+"/ticket-types", `{"name": "Adult"}`))
	postPrice(t, router, tierURL+"/prices", adultID, 45000)
	var floorID string
	if err := pool.QueryRow(t.Context(), "SELECT id FROM sections WHERE layout_id = $1", layout.ID).Scan(&floorID); err != nil {
		t.Fatalf("the Floor section: %v", err)
	}
	if rec := put(t, router, tierURL+"/places/"+floorID, `{"places": 100}`); rec.Code != http.StatusOK {
		t.Fatalf("set places: got %d\n%s", rec.Code, rec.Body)
	}
	rec := eventStep(t, router, id, "announce", `"3"`)
	if rec.Code != http.StatusOK {
		t.Fatalf("announce: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"4"`)
	if got := decodeMap(t, rec); got["status"] != "announced" || got["announced_at"] == nil {
		t.Errorf("announce: got %v; want announced with announced_at", got)
	}
	checkProblem(t, eventStep(t, router, id, "announce", `"4"`), http.StatusConflict,
		problemJSON(409, "can't announce an event with status announced", path))
}

func TestRescheduleEvent(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
		confirmed_at = now(), announced_at = now(), version = 2 WHERE id = $1`, id); err != nil {
		t.Fatalf("announce: %v", err)
	}
	path := eventPath(id) + "/reschedule"
	reschedule := func(ifMatch, body string) *httptest.ResponseRecorder {
		return sendIfMatch(t, router, http.MethodPost, path, ifMatch, "application/merge-patch+json", body)
	}

	rec := reschedule(`"2"`, `{"starts_at": "2027-03-21T20:00:00+03:00", "ends_at": "2027-03-21T23:00:00+03:00"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reschedule: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"3"`)
	got := decodeMap(t, rec)
	if got["status"] != "announced" || got["starts_at"] != "2027-03-21T17:00:00Z" || got["rescheduled_at"] == nil {
		t.Errorf("reschedule: got %v; want announced, starting 2027-03-21T17:00:00Z, with rescheduled_at", got)
	}

	checkProblem(t, reschedule(`"3"`, `{"name": "Duman (new date)"}`), http.StatusBadRequest,
		problemJSON(400, `unknown field "name"`, path))
	checkProblem(t, reschedule(`"3"`, `{"starts_at": "next Friday"}`), http.StatusBadRequest,
		fieldProblems(path, "starts_at", "must be a time like 2027-03-14T20:00:00+03:00 (RFC 3339, with its offset)"))
	checkProblem(t, reschedule(`"3"`, `{"on_sale_at": "2027-03-01T10:00:00+03:00"}`), http.StatusBadRequest,
		fieldProblems(path, "on_sale_at", "sales have opened: it can't change"))
	checkProblem(t, reschedule(`"2"`, `{}`), http.StatusPreconditionFailed, problemJSON(412, versionMismatchDetail, path))

	draft := postEvent(t, router, eventJSON(layout.ID, "Draft", 15))
	checkProblem(t, sendIfMatch(t, router, http.MethodPost, eventPath(draft)+"/reschedule", `"1"`, "application/json", `{}`),
		http.StatusConflict, problemJSON(409, "can't reschedule an event with status draft", eventPath(draft)+"/reschedule"))
}

func TestCancelEvent(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	announce := func(id string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
			confirmed_at = now(), announced_at = now(), version = 2 WHERE id = $1`, id); err != nil {
			t.Fatalf("announce: %v", err)
		}
	}
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	announce(id)
	path := eventPath(id) + "/cancel"

	rec := eventStep(t, router, id, "cancel", `"2"`)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"3"`)
	if got := decodeMap(t, rec); got["status"] != "cancelled" || got["cancelled_at"] == nil || got["announced_at"] == nil {
		t.Errorf("cancel: got %v; want cancelled, with announced_at and cancelled_at", got)
	}
	checkProblem(t, eventStep(t, router, id, "cancel", `"3"`), http.StatusConflict,
		problemJSON(409, "can't cancel an event with status cancelled", path))

	// An announced event that has ended took place.
	ended := postEvent(t, router, eventJSON(layout.ID, "Ended", 15))
	announce(ended)
	if _, err := pool.Exec(t.Context(), `UPDATE events SET starts_at = '2025-05-01T20:00:00Z',
		ends_at = '2025-05-01T23:00:00Z' WHERE id = $1`, ended); err != nil {
		t.Fatalf("move to the past: %v", err)
	}
	checkProblem(t, eventStep(t, router, ended, "cancel", `"2"`), http.StatusConflict,
		problemJSON(409, "event has ended: it took place and can't be cancelled", eventPath(ended)+"/cancel"))
}
