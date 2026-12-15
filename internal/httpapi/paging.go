package httpapi

import (
	"fmt"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// pageParams reads the limit and cursor query parameters of a paged list, both optional: without
// a limit it returns defaultLimit, without a cursor nil (the first page). Text it can't read is a
// 400 with a field error each; pageParams then writes that response and returns false. The
// limit's range is the service's rule; maxLimit is only for the message.
//
// C is the list's cursor type, and decode turns the text into one (a generic function, like
// <C> in Java).
func pageParams[C any](c *gin.Context, defaultLimit, maxLimit int, decode func(string) (C, error)) (*C, int, bool) {
	after, limit, problems := readPageParams(c, defaultLimit, maxLimit, decode)
	if len(problems) > 0 {
		writeValidationProblem(c, problems)
		return nil, 0, false
	}
	return after, limit, true
}

// readPageParams is pageParams without writing the response: it returns the problems instead, so
// a list with more query parameters can report them all in one 400.
func readPageParams[C any](c *gin.Context, defaultLimit, maxLimit int, decode func(string) (C, error)) (*C, int, []event.FieldError) {
	limit := defaultLimit
	var after *C
	var problems []event.FieldError
	if s := c.Query("limit"); s != "" {
		if n, err := strconv.Atoi(s); err != nil {
			problems = append(problems, event.FieldError{Field: "limit",
				Message: fmt.Sprintf("must be a whole number between 1 and %d", maxLimit)})
		} else {
			limit = n
		}
	}
	if s := c.Query("cursor"); s != "" {
		if cursor, err := decode(s); err != nil {
			problems = append(problems, event.FieldError{Field: "cursor", Message: "must be the next_cursor of a previous page"})
		} else {
			after = &cursor
		}
	}
	return after, limit, problems
}
