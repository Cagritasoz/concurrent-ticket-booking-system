package httpapi

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// This file decides which HTTP status each service error gets; problem.go decides how an error
// response looks. The errors themselves are defined in the event package, which knows nothing of
// HTTP.

// versionMismatchDetail is the 412's explanation, the same for every kind of object.
const versionMismatchDetail = "it has changed since you read it: GET it again, then repeat your request with its new ETag in If-Match"

// writeServiceError turns an error from a service of the event module into a response, like an
// @ExceptionHandler in a @ControllerAdvice: one mapping for every handler, so the same error is
// the same status wherever it comes from (an archived venue is a 409 whether you change it or
// create a hall in it). Errors the module defines get their status; anything else is a 500 whose
// cause is logged but never sent, since it may show internals (SQL, hosts).
func writeServiceError(c *gin.Context, logger *slog.Logger, err error) {
	var (
		invalid       *event.ValidationError
		emptySections *event.EmptySeatedSectionsError
		refused       *event.TransitionError
		notReady      *event.AnnounceError
		tooMany       *event.TooManyTicketsError
		inOtherTiers  *event.SeatsInOtherTiersError
		tooManyPlaces *event.TooManyPlacesError
		overCapacity  *event.OverCapacityError
		split         *event.SplitSectionsError
	)
	switch {
	case errors.As(err, &invalid): // errors.As also fills invalid, so its Fields can be sent
		writeValidationProblem(c, invalid.Fields)
	case errors.Is(err, event.ErrVenueNotFound), errors.Is(err, event.ErrHallNotFound),
		errors.Is(err, event.ErrLayoutNotFound), errors.Is(err, event.ErrSectionNotFound),
		errors.Is(err, event.ErrSeatNotFound), errors.Is(err, event.ErrSeatRowNotFound),
		errors.Is(err, event.ErrEventNotFound), errors.Is(err, event.ErrSeriesNotFound),
		errors.Is(err, event.ErrTierNotFound), errors.Is(err, event.ErrTicketTypeNotFound),
		errors.Is(err, event.ErrTierPriceNotFound), errors.Is(err, event.ErrPassNotFound),
		errors.Is(err, event.ErrPassPriceNotFound), errors.Is(err, event.ErrPassEventNotFound):
		writeProblem(c, http.StatusNotFound, err.Error())
	case errors.Is(err, event.ErrVersionMismatch):
		writeProblem(c, http.StatusPreconditionFailed, versionMismatchDetail)
	case errors.Is(err, event.ErrVenueArchived):
		writeProblem(c, http.StatusConflict, "venue is archived: restore it first")
	case errors.Is(err, event.ErrVenueNotArchived):
		writeProblem(c, http.StatusConflict, err.Error())
	case errors.Is(err, event.ErrHallArchived):
		writeProblem(c, http.StatusConflict, "hall is archived: restore it first")
	case errors.Is(err, event.ErrHallNotArchived):
		writeProblem(c, http.StatusConflict, err.Error())
	case errors.Is(err, event.ErrHallNameTaken):
		writeProblem(c, http.StatusConflict, "another hall of this venue already has this name")
	case errors.Is(err, event.ErrLayoutArchived):
		writeProblem(c, http.StatusConflict, "layout is archived: restore it first")
	case errors.Is(err, event.ErrLayoutNotArchived), errors.Is(err, event.ErrLayoutAlreadyActive), errors.Is(err, event.ErrLayoutNotActive):
		writeProblem(c, http.StatusConflict, err.Error())
	case errors.Is(err, event.ErrLayoutHasNoSections):
		writeProblem(c, http.StatusConflict, "layout has no sections: add one before activating it")
	case errors.Is(err, event.ErrLayoutNameTaken):
		writeProblem(c, http.StatusConflict, "another layout of this hall already has this name")
	case errors.Is(err, event.ErrLayoutNotDraft):
		writeProblem(c, http.StatusConflict, "layout is active: deactivate it first")
	case errors.Is(err, event.ErrSectionNameTaken):
		writeProblem(c, http.StatusConflict, "another section of this layout already has this name")
	case errors.As(err, &emptySections):
		writeProblem(c, http.StatusConflict, "layout has seated sections without seats: add seats to "+
			strings.Join(emptySections.Sections, ", ")+" before activating it")
	case errors.Is(err, event.ErrSectionNotSeated):
		writeProblem(c, http.StatusConflict, "section is standing: it has a capacity, not seats")
	case errors.Is(err, event.ErrSeatPositionTaken):
		writeProblem(c, http.StatusConflict, "another seat of this section is already at this row and seat position")
	case errors.Is(err, event.ErrSeatLabelTaken):
		writeProblem(c, http.StatusConflict, "another seat of this section already has this row and seat label")
	case errors.Is(err, event.ErrSeriesHasEvents):
		writeProblem(c, http.StatusConflict, "series has events: only an empty series can be deleted")
	case errors.Is(err, event.ErrSeriesHasPasses):
		writeProblem(c, http.StatusConflict, "series has passes: only an empty series can be deleted")
	case errors.Is(err, event.ErrEventNotDraft):
		writeProblem(c, http.StatusConflict, "event is not a draft: once submitted it changes through its lifecycle")
	case errors.Is(err, event.ErrEventAnnounced):
		writeProblem(c, http.StatusConflict, "event is announced: cancel it instead")
	case errors.As(err, &refused):
		writeProblem(c, http.StatusConflict, refused.Error())
	case errors.As(err, &notReady):
		writeProblem(c, http.StatusConflict, notReady.Error())
	case errors.Is(err, event.ErrHallSlotTaken):
		writeProblem(c, http.StatusConflict, "another event holds the hall at this time: choose another time, or withdraw that event")
	case errors.Is(err, event.ErrEventStarted):
		writeProblem(c, http.StatusConflict, "event has started: a date that has passed can't be submitted, confirmed, announced or rescheduled")
	case errors.Is(err, event.ErrEventEnded):
		writeProblem(c, http.StatusConflict, "event has ended: it took place and can't be cancelled")
	case errors.Is(err, event.ErrHasUpcomingEvents):
		writeProblem(c, http.StatusConflict, "it has upcoming events: they must take place or be cancelled first")
	case errors.Is(err, event.ErrUsedByEvents):
		writeProblem(c, http.StatusConflict, "events are in it: archive it instead, or delete its draft events first")
	case errors.Is(err, event.ErrLayoutHasEventsPastDraft):
		writeProblem(c, http.StatusConflict, "layout has events past the draft stage: it can't go back to a draft")
	case errors.Is(err, event.ErrVenuePlaceLocked):
		writeProblem(c, http.StatusConflict,
			"venue's address, location and time zone can't change: confirmed events are in it (a venue that moves is a new venue)")
	case errors.Is(err, event.ErrTierNameTaken):
		writeProblem(c, http.StatusConflict, "another tier of this event already has this name")
	case errors.Is(err, event.ErrTierHasTickets):
		writeProblem(c, http.StatusConflict, "tier has tickets: sold_as can't change")
	case errors.Is(err, event.ErrTierHasPrices):
		writeProblem(c, http.StatusConflict, "tier has prices: delete them before selling it only through passes")
	case errors.Is(err, event.ErrTierUsedByPass):
		writeProblem(c, http.StatusConflict, "a pass uses the tier: it can't go back to single")
	case errors.Is(err, event.ErrTierPassOnly):
		writeProblem(c, http.StatusConflict, "tier is sold only through passes: the pass's price applies, it has none of its own")
	case errors.Is(err, event.ErrPassNameTaken):
		writeProblem(c, http.StatusConflict, "another pass of this series already has this name")
	case errors.Is(err, event.ErrPassNotDraft):
		writeProblem(c, http.StatusConflict, "pass is not a draft: once announced it changes through its lifecycle")
	case errors.Is(err, event.ErrPassAnnounced):
		writeProblem(c, http.StatusConflict, "pass is announced: cancel it instead")
	case errors.Is(err, event.ErrPassSetupLocked):
		writeProblem(c, http.StatusConflict, "pass has been announced: its prices and events can't change")
	case errors.Is(err, event.ErrPassPriceNameTaken):
		writeProblem(c, http.StatusConflict, "another price of this pass already has this name")
	case errors.Is(err, event.ErrPassCoversEvent):
		writeProblem(c, http.StatusConflict, "the pass already covers this event: change its tier instead")
	case errors.Is(err, event.ErrTierNotSoldViaPasses):
		writeProblem(c, http.StatusConflict, "tier is sold only as single tickets: make it pass_only or shared first")
	case errors.Is(err, event.ErrPassLayoutMismatch):
		writeProblem(c, http.StatusConflict, "a same_seat pass keeps one seat for every event: its events must be in one layout")
	case errors.Is(err, event.ErrEventCancelled):
		writeProblem(c, http.StatusConflict, "event is cancelled: a pass can't cover it")
	case errors.Is(err, event.ErrEventHasPasses):
		writeProblem(c, http.StatusConflict, "passes cover the event: take it out of them before deleting it or changing its series or currency")
	case errors.Is(err, event.ErrEventInSameSeatPass):
		writeProblem(c, http.StatusConflict, "a same_seat pass covers the event: its events stay in one layout, so take it out of the pass before moving it")
	case errors.Is(err, event.ErrTierInPass):
		writeProblem(c, http.StatusConflict, "a pass takes tickets from the tier: give the pass another tier, or take the event out of it, first")
	case errors.Is(err, event.ErrPassHasPrices):
		writeProblem(c, http.StatusConflict, "pass has prices: its currency can't change")
	case errors.Is(err, event.ErrPassHasEvents):
		writeProblem(c, http.StatusConflict, "pass covers events: take them out before changing its currency")
	case errors.Is(err, event.ErrTicketTypeNameTaken):
		writeProblem(c, http.StatusConflict, "another ticket type of this event already has this name")
	case errors.Is(err, event.ErrTierPriceExists):
		writeProblem(c, http.StatusConflict, "this ticket type already has a price in this tier: change it instead")
	case errors.Is(err, event.ErrEventHasPrices):
		writeProblem(c, http.StatusConflict, "event has prices: its currency can't change")
	case errors.Is(err, event.ErrEventHasTickets):
		writeProblem(c, http.StatusConflict, "event has tickets: take them out of its tiers before moving it to another layout")
	case errors.Is(err, event.ErrSectionHasTickets):
		writeProblem(c, http.StatusConflict, "section has tickets: take its seats or places out of the events' tiers first")
	case errors.Is(err, event.ErrSeatHasTickets):
		writeProblem(c, http.StatusConflict, "seats with tickets can't be deleted: take them out of the events' tiers first")
	case errors.Is(err, event.ErrTierNotSeated):
		writeProblem(c, http.StatusConflict, "tier is standing: it is given places, not seats")
	case errors.As(err, &tooMany):
		writeProblem(c, http.StatusBadRequest, fmt.Sprintf(
			"the request names %d seats: at most %d in one request", tooMany.Seats, event.MaxTicketsPerRequest))
	case errors.As(err, &inOtherTiers):
		writeProblem(c, http.StatusConflict, inOtherTiers.Error()+`: send "move": true to move them to this tier`)
	case errors.Is(err, event.ErrTierNotStanding):
		writeProblem(c, http.StatusConflict, "tier is seated: it is given seats, not places")
	case errors.Is(err, event.ErrSectionNotStanding):
		writeProblem(c, http.StatusConflict, "section is seated: it has seats, not places")
	case errors.As(err, &tooManyPlaces):
		writeProblem(c, http.StatusBadRequest, fmt.Sprintf(
			"the request changes %d places: at most %d in one request", tooManyPlaces.Places, event.MaxTicketsPerRequest))
	case errors.As(err, &overCapacity):
		writeProblem(c, http.StatusConflict, overCapacity.Error())
	case errors.As(err, &split):
		writeProblem(c, http.StatusConflict, split.Error())
	case errors.Is(err, event.ErrTicketSetupLocked):
		writeProblem(c, http.StatusConflict, "event has been announced: its tiers, ticket types, prices and tickets can't change")
	default: // Handle unexpected errors.
		logger.ErrorContext(c.Request.Context(), "request failed", "error", err)
		writeProblem(c, http.StatusInternalServerError, "")
	}
}
