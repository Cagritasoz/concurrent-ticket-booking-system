# 03 · Architecture

## Package layout

### Today

```
.
├── cmd/
│   ├── ticketing/main.go            # composition root: config → logger → Postgres pool → router → listener → http.Server; graceful shutdown
│   └── migrate/main.go              # migration command: up, down, version, force
├── internal/
│   ├── config/                      # environment variables → typed Config + Validate()
│   ├── event/                       # MODULE: venues, halls, layouts, sections, seats, events (drafts so far), series, tiers, ticket types, prices, seated and standing tickets, passes with their prices and events
│   │   ├── venue.go                 # Venue (the module's own type), VenueStatus, the venue errors, row → Venue
│   │   ├── errors.go                # ErrVersionMismatch, shared by every versioned object of the module
│   │   ├── venue_input.go           # VenueInput, its validation, ValidationError / FieldError
│   │   ├── venue_service.go         # VenueService (Get, Create, List by status in keyset pages, Update in a locked transaction, Archive, Restore, Delete; every change checks the version) on top of the generated queries
│   │   ├── hall.go                  # Hall, HallStatus, the hall errors, row → Hall
│   │   ├── hall_input.go            # HallInput and its validation
│   │   ├── hall_service.go          # HallService (Get, Create, List a venue's halls by status, Update, Archive, Restore, Delete; every change locks the venue FOR SHARE before the hall FOR UPDATE)
│   │   ├── layout.go                # Layout, LayoutStatus (draft, active, archived), the layout errors, row → Layout
│   │   ├── layout_input.go          # LayoutInput and its validation
│   │   ├── layout_service.go        # LayoutService (Get, Create, List a hall's layouts by status, Update, Activate, Deactivate, Archive, Restore as a draft, Delete; every change locks the venue and the hall FOR SHARE before the layout FOR UPDATE)
│   │   ├── section.go               # Section, SectionKind (seated, standing), the section errors and ErrLayoutNotDraft, row → Section
│   │   ├── section_input.go         # SectionInput and its validation (the capacity follows the kind; the kind can't change)
│   │   ├── section_service.go       # SectionService (Get, Create, List a layout's sections, Update, Delete; every change needs a draft layout and locks the venue, the hall and the layout FOR SHARE before the section FOR UPDATE)
│   │   ├── seat.go                  # Seat, SeatType (standard, wheelchair, companion), the seat errors, row → Seat
│   │   ├── seat_input.go            # SeatInput, SeatRowInput (a range or seats one by one) and their validation, expanding rows into seats
│   │   ├── event.go                 # Event, EventStatus (draft, submitted, confirmed, announced, cancelled), the event errors, row → Event (times in UTC)
│   │   ├── event_input.go           # EventInput and its validation (the times against each other, the start in the future, the currency's shape)
│   │   ├── event_service.go         # EventService (Get, Create a draft in an active layout, List one status by start time in keyset pages, ListBySeries, Update a draft, Delete before announcing; passes keep a covered event's series, currency and, for a same_seat pass, layout)
│   │   ├── event_lifecycle.go       # EventAction (submit, confirm, decline, withdraw, announce, reschedule, cancel), the status table (the state machine, plain Go), TransitionError, nextStatus
│   │   ├── event_lifecycle_service.go # EventService's lifecycle steps (Submit: locks the layout tree, then the event, and takes the hall's slot; Confirm; Decline with a reason; Withdraw; Announce with its readiness checks; Reschedule an announced event's times; Cancel an announced event until it ends), AnnounceError (every problem at once), EventTimes, ErrHallSlotTaken, ErrEventStarted, ErrEventEnded
│   │   ├── seat_service.go          # SeatService (Get, CreateRows in one statement, List a section's seats, Update, Delete, DeleteRow; every change needs a draft layout and a seated section, locked FOR SHARE with the tree above it)
│   │   ├── series.go                # Series, SeriesInput and its validation, the series errors, row → Series
│   │   ├── series_service.go        # SeriesService (Get, Create, List by name in keyset pages, Update, Delete an empty series)
│   │   ├── pass.go                  # Pass, PassSeatSelection (same_seat, per_event), PassStatus (draft, announced, cancelled), PassInput and its validation (kind and seat selection fixed at creation), the pass errors, row → Pass
│   │   ├── pass_service.go          # PassService (Get, Create in a series, List a series' passes by name, Update a draft, Delete a draft; changes lock the pass FOR UPDATE; the currency stays while it has prices or events)
│   │   ├── pass_price.go            # PassPrice, PassPriceInput and its validation (the amount as a tier price's), the pass price errors (and ErrPassSetupLocked), row → PassPrice
│   │   ├── pass_price_service.go    # PassPriceService (Get, Create, List a pass's options, Update, Delete; every change locks the pass FOR UPDATE before the option and needs it a draft: lockPassSetup)
│   │   ├── pass_event.go            # PassEvent, PassEventInput, the errors of the events a pass covers (ErrPassEventNotFound, ErrPassCoversEvent, ErrTierNotSoldViaPasses, ErrPassLayoutMismatch, ErrEventCancelled) and of what passes block (ErrEventHasPasses, ErrEventInSameSeatPass, ErrTierInPass, ErrPassHasEvents, ErrPassHasPrices), row → PassEvent
│   │   ├── pass_event_service.go    # PassEventService (Get, Create, List by start time, Update the tier, Delete; locks the pass FOR UPDATE, then the event FOR SHARE, then the row; checks the event, the tier and a same_seat pass's layout)
│   │   ├── tier.go                  # Tier, TierKind (seated, standing), SoldAs (seat, section), SoldVia (single, pass_only, shared), TierInput and its validation, the tier errors, row → Tier
│   │   ├── tier_service.go          # TierService (Get, Create, List an event's tiers, Update, Delete; every change locks the event FOR UPDATE before the tier and needs it not announced; a pass_only tier has no prices, a tier a pass uses stays sold through passes; a tier a pass uses can't be deleted)
│   │   ├── ticket_type.go           # TicketType, Visibility (public, admin), TicketTypeInput and its validation, the ticket type errors, row → TicketType
│   │   ├── ticket_type_service.go   # TicketTypeService (Get, Create, List an event's types, Update, Delete; every change locks the event FOR UPDATE before the type and needs it not announced)
│   │   ├── tier_price.go            # TierPrice, MaxPriceAmount, TierPriceInput, the price errors (and ErrEventHasPrices), row → TierPrice
│   │   ├── tier_price_service.go    # TierPriceService (Get, Create, List an event's price matrix, Update the amount, Delete; every change locks the event FOR UPDATE before the price and needs it not announced; a pass_only tier can't be priced)
│   │   ├── ticket.go                # SeatSelection, AddedSeats, PlacesChange, TierPlaces, MaxTicketsPerRequest, the ticket errors (ErrTierNotSeated, ErrTierNotStanding, ErrSectionNotStanding, TooManyTicketsError, TooManyPlacesError, SeatsInOtherTiersError, OverCapacityError, SplitSectionsError; what tickets block: ErrSectionHasTickets, ErrSeatHasTickets, ErrEventHasTickets)
│   │   ├── ticket_service.go        # TicketService (AddSeats: puts seats in a seated tier, one ticket per seat, in bulk, with the event locked FOR UPDATE and the layout FOR SHARE; RemoveSeats: deletes the selected seats' tickets of the tier; SetPlaces: sets a standing tier's places in a standing section within its capacity; ListPlaces; a tier sold as whole sections takes whole sections only, and a section sold whole never has tickets in another tier, checked after writing)
│   │   ├── ticket_list.go           # Ticket, TicketStatus, TicketFilter, TicketCursor, TicketPage; TicketService.ListTickets: an event's tickets in the layout's order, in keyset pages of up to 500, narrowed to a tier or section
│   │   ├── queries/                 # the SQL sqlc reads: venues.sql, halls.sql, layouts.sql, sections.sql, seats.sql, events.sql, series.sql, passes.sql, pass_prices.sql, pass_events.sql, tiers.sql, ticket_types.sql, tier_prices.sql, tickets.sql
│   │   └── eventdb/                 # sqlc-generated (db.go, models.go with one struct per table; venues.sql.go, halls.sql.go, layouts.sql.go, sections.sql.go, seats.sql.go, events.sql.go, series.sql.go, passes.sql.go, pass_prices.sql.go, pass_events.sql.go, tiers.sql.go, ticket_types.sql.go, tier_prices.sql.go, tickets.sql.go) + hand-written tests
│   ├── platform/
│   │   ├── postgres/                # connection pool (pgxpool), Migrator (golang-migrate), WithTx, constraint error checks
│   │   │   └── pgtest/              # a fresh database per test on a Testcontainers Postgres (or TEST_DATABASE_URL)
│   │   └── telemetry/               # slog logger setup, request-ID context + log handler
│   └── httpapi/                     # Gin router, middleware, health handlers, Readiness, venue handlers, hall handlers (halls.go), layout handlers (layouts.go), section handlers (sections.go), seat handlers (seats.go), event handlers (events.go, with the lifecycle steps), series handlers (series.go), pass handlers (passes.go), pass price handlers (pass_prices.go), handlers of the events a pass covers (pass_events.go), tier handlers (tiers.go), ticket type handlers (ticket_types.go), price handlers (tier_prices.go), ticket handlers (tickets.go), limit and cursor parsing (paging.go), service error → HTTP status mapping for every handler (errors.go: writeServiceError), strict JSON decoding, JSON Merge Patch (patch.go), ETag and If-Match (etag.go), Problem Details errors
├── migrations/                      # SQL migrations (NNNNNN_name.up.sql / .down.sql), one per table, embedded by migrations.go
├── examples/                        # early learning code, not part of the app (see 09-examples.md)
├── docs/open/                       # this documentation
├── sqlc.yaml                        # sqlc settings: schema from migrations/, queries per module, Go types
├── docker-compose.yaml              # Postgres; Redis + redis-commander (used by the examples)
├── Makefile                         # short commands: make test, make lint, make check, make generate, ...
├── .golangci.yml                    # golangci-lint configuration
├── .github/workflows/ci.yaml        # GitHub Actions: lint, sqlc diff, test, migrations, build
├── .github/pull_request_template.md # what a pull request says, and the checks to tick off
├── .gitattributes                   # keeps Go files LF on Windows
├── .env.example                     # documented example configuration
└── go.mod / go.sum
```

### Target

Folders marked *(planned)* don't exist yet; the milestone that adds them is in brackets.

```
.
├── cmd/
│   ├── ticketing/main.go            # composition root: config → clients → modules → HTTP server + workers; graceful shutdown
│   └── migrate/main.go              # migration command
├── internal/
│   ├── config/                      # env vars → typed Config + Validate()
│   ├── platform/                    # infrastructure client setup ONLY, no business rules
│   │   ├── postgres/                # pgxpool, Migrator, WithTx, constraint error checks (e.g. IsUniqueViolation)
│   │   │   └── pgtest/              # a fresh database per test on a Testcontainers Postgres (or TEST_DATABASE_URL), optionally migrated
│   │   ├── redis/                   # (planned, M5) client constructor (returns an error, never exits)
│   │   ├── elastic/                 # (planned, M8) client constructor
│   │   └── telemetry/               # slog setup, request IDs; Prometheus registry later (M9)
│   ├── auth/                        # (planned, M2) OIDC verifier, Principal{Subject, Roles}, ctx helpers (no Gin)
│   ├── org/                         # (planned, M2) MODULE: organizations (venue operators, organizers), memberships, venue access grants
│   ├── event/                       # MODULE: venues, halls, layouts, sections, seats, events, price tiers, tickets (venue service done; the rest M1)
│   │   ├── venue.go venue_service.go ...  # the module's types, errors and services
│   │   ├── queries/*.sql
│   │   └── eventdb/                 # sqlc-generated
│   ├── booking/                     # (planned, M3–M7) MODULE: holds, bookings, idempotency, payments, webhooks, reconciliation
│   │   ├── booking.go               # Booking, Status, transition table (pure, unit-tested)
│   │   ├── service.go idempotency.go payment.go holds.go expiry.go reconcile.go
│   │   ├── queries/*.sql
│   │   ├── bookingdb/               # sqlc-generated
│   │   ├── redishold/               # HoldCache implementation: SET NX PX + Lua compare-and-delete
│   │   └── stripepay/               # PaymentGateway implementation (stripe-go) + webhook signature verification
│   ├── search/                      # (planned, M8) MODULE: mapping, outbox consumer, queries, alias-swap rebuild
│   └── httpapi/                     # Gin: router, middleware, handlers, error → status mapping, health
├── web/                             # (planned, after M2) the frontend: TypeScript + React, admin and customer UI
├── examples/                        # early learning code, not part of the app
├── migrations/                      # golang-migrate files, shared by all modules (one schema history)
├── sqlc.yaml
├── dev/keycloak/realm.json          # (planned, M2)
├── loadtest/                        # (planned, M9) k6 scripts
├── docs/open/                       # documentation
├── docker-compose.yaml
├── Makefile
├── .golangci.yml
├── .github/workflows/ci.yaml
└── .github/pull_request_template.md
```

## Dependency rules

- **Dependencies point inward.** `httpapi` and the infrastructure packages depend on the modules;
  the modules never import `httpapi`, Gin or an infrastructure client directly. Go rejects import
  cycles at compile time, which helps keep this.
- **Gin only in `internal/httpapi`.** Services never see `*gin.Context`. Handlers translate HTTP
  into plain Go calls and back, like `@RestController` classes in Spring.
- **Each module owns its SQL and its generated sqlc package.** Modules talk to each other through
  small interfaces, e.g. `booking` reads prices through a `TicketCatalog` interface that
  `event.Service` satisfies.
- `internal/` is enforced by the Go compiler: nothing outside this module can import it.

## Go conventions

- `context.Context` is the first parameter of anything doing I/O. `context.Background()` is
  created only in `main` (and in tests), never inside library code.
- Library code returns errors and never calls `log.Fatal` or `os.Exit`; only `main` decides to
  exit.
- Errors are wrapped with `fmt.Errorf("...: %w", err)` and compared with `errors.Is` / `errors.As`.
  An error is ignored only explicitly (`_ =`) with a comment saying why.
- **Few interfaces, defined by the package that uses them**, and only where something external
  must be faked or broken in tests: `PaymentGateway`, `HoldCache`, the search indexer, the clock.
  Postgres access stays concrete (sqlc + a transaction helper) and is tested against real
  Postgres.
- **Explicit dependency injection** through constructors (`NewXxx(deps...)`), wired by hand in
  `cmd/ticketing`. No DI framework, no global mutable state. (Gin's release mode is the one
  unavoidable global, set once in `httpapi`'s `init`.)
- **Logging:** one `*slog.Logger` is created in `run` and passed to whoever needs it; there is no
  `slog.SetDefault`. Code that runs during a request logs with `logger.XxxContext(ctx, ...)` so
  the request ID is added. Never log the whole config, since it will contain secrets.
- Money is integer minor units plus a currency code, never floats.
- Background workers (hold expiry, payment reconciliation, search indexing) are goroutines in the
  same binary, coordinated with `SELECT … FOR UPDATE SKIP LOCKED` so several replicas are safe.
  A goroutine needs its own panic recovery; the HTTP recovery middleware can't catch it.
- Avoid copying Java/Spring patterns: no giant service structs, no repository interface around
  every table, no generic `utils` or `common` packages.
