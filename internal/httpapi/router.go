// Package httpapi is the HTTP layer of the application: the Gin router, middleware and handlers.
//
// Gin is used only inside this package. Services in other packages never see *gin.Context;
// handlers here translate between HTTP and plain Go calls, like @RestController classes in Spring.
package httpapi

import (
	"log/slog"

	"github.com/gin-gonic/gin"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// init runs once, automatically, when the package is loaded (like a static {} block in Java).
// Release mode stops Gin from printing its debug output (route list, warnings) to the console.
// Gin keeps the mode in a global variable, so it is set here once instead of in NewRouter.
func init() {
	gin.SetMode(gin.ReleaseMode)
}

// NewRouter builds the Gin engine with its middleware and routes. The services are passed in
// ready-made (created in cmd/ticketing), like beans injected into a controller's constructor.
func NewRouter(logger *slog.Logger, readiness *Readiness, database Pinger,
	venues *event.VenueService, halls *event.HallService, layouts *event.LayoutService,
	sections *event.SectionService, seats *event.SeatService, events *event.EventService,
	series *event.SeriesService, tiers *event.TierService, ticketTypes *event.TicketTypeService,
	prices *event.TierPriceService, tickets *event.TicketService, passes *event.PassService,
	passPrices *event.PassPriceService, passEvents *event.PassEventService) *gin.Engine {
	// gin.New() starts with no middleware. gin.Default() would add Gin's own logger and recovery,
	// which write plain text to the console. We add our own so every log line goes through slog.
	router := gin.New()

	// By default Gin trusts the X-Forwarded-For header from any client when working out the
	// client IP, so anyone could fake their IP in our logs. We have no proxy in front of the app,
	// so trust none. With nil this call cannot fail, so its error is ignored on purpose.
	_ = router.SetTrustedProxies(nil)

	// Middleware runs for every request, in the order added, like servlet filters.
	// requestID comes first so every later log line has the ID. requestLogger comes before
	// recovery so it wraps it and also logs requests that panicked (as 500).
	// All functions below return a gin.HandlerFunc
	router.Use(
		requestID(),
		requestLogger(logger),
		recovery(logger),
	)

	// no () for healthz → passes the function itself, doesn't call it.
	// It doesn't run it at that point; it stores it and calls it
	// later, once per request, passing in that request's *gin.Context.
	// In a way the following code is saying when a request is sent to this path call this handler func.
	// We can think of it like spring's controller method.
	router.GET("/healthz", healthz)
	router.GET("/readyz", readyz(readiness, database, logger))

	// The admin API. A route group shares its path prefix (like @RequestMapping on a controller
	// class) and can get its own middleware: M2 adds authentication to this group only.
	admin := router.Group("/api/v1/admin")
	venueRoutes := venueHandler{service: venues, logger: logger}
	// venueRoutes.get is a "method value": the method bound to this venueRoutes, passed without
	// calling it, so Gin can call it per request like the functions above.
	admin.POST("/venues", venueRoutes.create)
	admin.GET("/venues", venueRoutes.list)
	admin.GET("/venues/:id", venueRoutes.get)
	admin.PATCH("/venues/:id", venueRoutes.update)
	admin.DELETE("/venues/:id", venueRoutes.delete)
	admin.POST("/venues/:id/archive", venueRoutes.archive)
	admin.POST("/venues/:id/restore", venueRoutes.restore)

	hallRoutes := hallHandler{service: halls, logger: logger}
	admin.POST("/venues/:id/halls", hallRoutes.create)
	admin.GET("/venues/:id/halls", hallRoutes.list)
	admin.GET("/halls/:id", hallRoutes.get)
	admin.PATCH("/halls/:id", hallRoutes.update)
	admin.DELETE("/halls/:id", hallRoutes.delete)
	admin.POST("/halls/:id/archive", hallRoutes.archive)
	admin.POST("/halls/:id/restore", hallRoutes.restore)

	layoutRoutes := layoutHandler{service: layouts, logger: logger}
	admin.POST("/halls/:id/layouts", layoutRoutes.create)
	admin.GET("/halls/:id/layouts", layoutRoutes.list)
	admin.GET("/layouts/:id", layoutRoutes.get)
	admin.PATCH("/layouts/:id", layoutRoutes.update)
	admin.DELETE("/layouts/:id", layoutRoutes.delete)
	admin.POST("/layouts/:id/activate", layoutRoutes.activate)
	admin.POST("/layouts/:id/deactivate", layoutRoutes.deactivate)
	admin.POST("/layouts/:id/archive", layoutRoutes.archive)
	admin.POST("/layouts/:id/restore", layoutRoutes.restore)

	sectionRoutes := sectionHandler{service: sections, logger: logger}
	admin.POST("/layouts/:id/sections", sectionRoutes.create)
	admin.GET("/layouts/:id/sections", sectionRoutes.list)
	admin.GET("/sections/:id", sectionRoutes.get)
	admin.PATCH("/sections/:id", sectionRoutes.update)
	admin.DELETE("/sections/:id", sectionRoutes.delete)

	seatRoutes := seatHandler{service: seats, logger: logger}
	admin.POST("/sections/:id/seats", seatRoutes.createRows)
	admin.GET("/sections/:id/seats", seatRoutes.list)
	admin.DELETE("/sections/:id/seats", seatRoutes.deleteRow)
	admin.GET("/seats/:id", seatRoutes.get)
	admin.PATCH("/seats/:id", seatRoutes.update)
	admin.DELETE("/seats/:id", seatRoutes.delete)

	eventRoutes := eventHandler{service: events, logger: logger}
	admin.POST("/events", eventRoutes.create)
	admin.GET("/events", eventRoutes.list)
	admin.GET("/events/:id", eventRoutes.get)
	admin.PATCH("/events/:id", eventRoutes.update)
	admin.DELETE("/events/:id", eventRoutes.delete)
	admin.POST("/events/:id/submit", eventRoutes.submit)
	admin.POST("/events/:id/confirm", eventRoutes.confirm)
	admin.POST("/events/:id/decline", eventRoutes.decline)
	admin.POST("/events/:id/announce", eventRoutes.announce)
	admin.POST("/events/:id/reschedule", eventRoutes.reschedule)
	admin.POST("/events/:id/withdraw", eventRoutes.withdraw)
	admin.POST("/events/:id/cancel", eventRoutes.cancel)

	seriesRoutes := seriesHandler{service: series, events: events, logger: logger}
	admin.POST("/series", seriesRoutes.create)
	admin.GET("/series", seriesRoutes.list)
	admin.GET("/series/:id", seriesRoutes.get)
	admin.PATCH("/series/:id", seriesRoutes.update)
	admin.DELETE("/series/:id", seriesRoutes.delete)
	admin.GET("/series/:id/events", seriesRoutes.listEvents)

	tierRoutes := tierHandler{service: tiers, logger: logger}
	admin.POST("/events/:id/tiers", tierRoutes.create)
	admin.GET("/events/:id/tiers", tierRoutes.list)
	admin.GET("/tiers/:id", tierRoutes.get)
	admin.PATCH("/tiers/:id", tierRoutes.update)
	admin.DELETE("/tiers/:id", tierRoutes.delete)

	ticketTypeRoutes := ticketTypeHandler{service: ticketTypes, logger: logger}
	admin.POST("/events/:id/ticket-types", ticketTypeRoutes.create)
	admin.GET("/events/:id/ticket-types", ticketTypeRoutes.list)
	admin.GET("/ticket-types/:id", ticketTypeRoutes.get)
	admin.PATCH("/ticket-types/:id", ticketTypeRoutes.update)
	admin.DELETE("/ticket-types/:id", ticketTypeRoutes.delete)

	priceRoutes := tierPriceHandler{service: prices, logger: logger}
	admin.POST("/tiers/:id/prices", priceRoutes.create)
	admin.GET("/events/:id/prices", priceRoutes.list)
	admin.GET("/tiers/:id/prices/:ticket_type_id", priceRoutes.get)
	admin.PATCH("/tiers/:id/prices/:ticket_type_id", priceRoutes.update)
	admin.DELETE("/tiers/:id/prices/:ticket_type_id", priceRoutes.delete)

	ticketRoutes := ticketHandler{service: tickets, logger: logger}
	admin.POST("/tiers/:id/seats", ticketRoutes.addSeats)
	admin.POST("/tiers/:id/seats/remove", ticketRoutes.removeSeats)
	admin.PUT("/tiers/:id/places/:section_id", ticketRoutes.setPlaces)
	admin.GET("/tiers/:id/places", ticketRoutes.listPlaces)
	admin.GET("/events/:id/tickets", ticketRoutes.list)

	passRoutes := passHandler{service: passes, logger: logger}
	admin.POST("/series/:id/passes", passRoutes.create)
	admin.GET("/series/:id/passes", passRoutes.list)
	admin.GET("/passes/:id", passRoutes.get)
	admin.PATCH("/passes/:id", passRoutes.update)
	admin.DELETE("/passes/:id", passRoutes.delete)

	passPriceRoutes := passPriceHandler{service: passPrices, logger: logger}
	admin.POST("/passes/:id/prices", passPriceRoutes.create)
	admin.GET("/passes/:id/prices", passPriceRoutes.list)
	admin.GET("/pass-prices/:id", passPriceRoutes.get)
	admin.PATCH("/pass-prices/:id", passPriceRoutes.update)
	admin.DELETE("/pass-prices/:id", passPriceRoutes.delete)

	passEventRoutes := passEventHandler{service: passEvents, logger: logger}
	admin.POST("/passes/:id/events", passEventRoutes.create)
	admin.GET("/passes/:id/events", passEventRoutes.list)
	admin.GET("/passes/:id/events/:event_id", passEventRoutes.get)
	admin.PATCH("/passes/:id/events/:event_id", passEventRoutes.update)
	admin.DELETE("/passes/:id/events/:event_id", passEventRoutes.delete)

	return router
}
