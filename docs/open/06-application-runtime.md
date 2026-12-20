# 06 · Application runtime

How the running application works today. This changes as milestones are added; planned behavior
is marked as such.

## Startup

The binary is `cmd/ticketing`. `main` creates the root `context.Context` with
`signal.NotifyContext`, so the context is cancelled on Ctrl+C (`os.Interrupt`) or SIGTERM. It
calls `run(ctx)` and exits with code 1 if `run` returns an error (the error is printed to stderr),
or 0 after a clean shutdown. `main` is the only place that calls `os.Exit`.

`run` is the composition root: it creates every part and connects them by hand, in this order:

1. **Config:** `config.Load(os.LookupEnv)` reads and validates the environment
   ([07-configuration](07-configuration.md)). Invalid values stop startup with all problems listed.
2. **Logger:** `telemetry.NewLogger(level, format, os.Stdout)`.
3. Log `starting ticketing` with selected config fields (never the whole config).
4. **Postgres:** `postgres.NewPool` creates the connection pool and pings the database, allowing
   5 seconds. If it can't connect, `run` fails here, before the port is opened. A deferred `Close()`
   closes the pool last, after the HTTP server. Then it logs `connected to postgres`.
5. **Services, readiness and router:** the module services on the pool (`event.NewVenueService`, `event.NewHallService`),
   a `httpapi.Readiness` (starts as not ready) and `httpapi.NewRouter`, which gets the services
   and also the pool for the `/readyz` check.
6. **Listener:** `net.Listen("tcp", HTTP_ADDR)` opens the port. If the port is taken, `run` fails
   here.
7. **Server:** an `http.Server` with the router as its handler and all timeouts from config.
   A deferred `Close()` in `run` closes it (listener and open connections) on every way out.
   `run` then hands the listener and server to `serve`, which does the remaining steps. (`serve`
   is separate so tests can run it with their own handler; whoever creates the server closes
   it.)
8. **Serve:** `server.Serve(listener)` runs in its own goroutine. It accepts connections, one
   goroutine per connection, and sends its result to a channel when it stops.
9. **Ready:** mark readiness as ready, log `http server listening`.
10. **Wait:** `serve` waits (`select`) for whichever comes first: the server stopping on its own,
   which is an error, or the context being cancelled, which starts the shutdown.

## Graceful shutdown

On Ctrl+C or SIGTERM `serve` logs `shutdown started` and then:

1. **Marks the app not ready**, so `/readyz` answers 503.
2. **Calls `server.Shutdown`** with a deadline of `SHUTDOWN_TIMEOUT` (default 20s). It stops
   accepting new connections, closes idle ones, and waits for in-flight requests to finish.
3. **Waits for `Serve` to return** `http.ErrServerClosed`, its normal way of ending after
   `Shutdown`.
4. Logs `shutdown complete` and returns `nil`, so the process exits with code 0.

If requests are still running when the deadline passes, `serve` (and so `run`) returns an error
(exit code 1) and the deferred `Close()` force-closes the remaining connections.

Both paths are covered by tests in `cmd/ticketing/main_test.go`: a request that is still running
when shutdown starts gets its full response, and one that outlives the deadline is cut off with a
deadline error.

After the first signal, signal handling is released: **a second Ctrl+C kills the process
immediately**, for when you don't want to wait for the deadline.

Notes:
- `Shutdown` closes the listener at once, so marking the app not ready mainly matters for
  requests already on open keep-alive connections. Behind a load balancer, a short pause between
  "not ready" and `Shutdown` (so the balancer notices) can be added if a deployment needs it.
- On Windows, Ctrl+C in the terminal triggers the shutdown. SIGTERM is what Linux containers
  receive from Docker and Kubernetes.

## Database

`internal/platform/postgres` creates a `pgxpool.Pool`, the Hikari equivalent. Nothing creates it
automatically: `run` builds it, passes it to whatever needs it, and closes it.

The pool uses pgx's defaults: at most 4 connections or the CPU count if that is larger, no minimum,
a 1-hour connection lifetime and a 30-minute idle timeout. `pool_max_conns` and similar settings can
be added to `DATABASE_URL` without code.

Unlike Hikari's `connectionTimeout`, the pool has no setting for how long to wait for a free
connection: a query waits until its `context` is cancelled or times out.

The tables come from the migrations in `migrations/`. The app doesn't run them and doesn't check
which version the database is at: `make migrate-up` is run before starting the app (see
[08-development](08-development.md#database-migrations)).

## HTTP server

`http.Server` is used instead of Gin's `router.Run()`, which has no timeouts. Each timeout limits
one phase of a request (values and defaults in [07-configuration](07-configuration.md)):

| Timeout | Limits | Protects against |
|---|---|---|
| `ReadHeaderTimeout` | reading the request headers | clients sending headers very slowly (Slowloris) |
| `ReadTimeout` | reading the whole request | slow uploads holding a connection |
| `WriteTimeout` | writing the response | slow readers holding a connection |
| `IdleTimeout` | idle keep-alive connections | idle connections piling up |

The server's own errors (e.g. a failed TLS handshake) are logged through slog at error level.

## Request pipeline

Gin runs in release mode, created with `gin.New()` (no built-in logger or recovery), and trusts
no proxy headers when working out the client IP. Every request passes through this middleware
chain, in order:

| Order | Middleware | What it does |
|---|---|---|
| 1 | `requestID` | Reuses a valid incoming `X-Request-ID` (1–64 chars of `A-Z a-z 0-9 - _ .`), otherwise generates a UUID. Stores it in the request's context and sets the `X-Request-ID` response header. |
| 2 | `requestLogger` | After the handler finishes, logs one `http request` line with `method`, `path`, `status`, `duration_ms`, `client_ip` (and `request_id`). Level: 5xx → ERROR, 4xx → WARN, `/healthz` and `/readyz` → DEBUG, everything else → INFO. |
| 3 | `recovery` | Turns a panic in a handler into a `500 {"error":"internal server error"}` and logs `panic recovered` with the panic value and stack trace. Panics in goroutines started by a handler are not caught. |
| 4 | handler | The route's handler. |

Unknown routes get Gin's default `404 page not found`.

## Endpoints

| Method | Path | Response | Purpose |
|---|---|---|---|
| GET | `/healthz` | `200 {"status":"ok"}` | **Liveness:** the process is alive. Always 200; it never checks dependencies, because restarting the app doesn't fix a database outage. |
| GET | `/readyz` | `200 {"status":"ready"}` or `503 {"status":"not ready"}` | **Readiness:** the app should receive traffic. Ready once the listener is open; not ready as soon as shutdown starts, or while Postgres doesn't answer a ping within 2 seconds. The reason is logged as `readiness check failed`, never sent to the client. It recovers by itself when Postgres returns. |
| POST | `/api/v1/admin/venues` | `201` with the venue, its `ETag` and a `Location` header, or `400` / `413` / `415` | **Create a venue.** |
| GET | `/api/v1/admin/venues?status=active&limit=20&cursor=...` | `200` with one page of venues, or `400` (bad `status`, `limit` or `cursor`) | **List venues** of one status, sorted by name, page by page. |
| GET | `/api/v1/admin/venues/{id}` | `200` with the venue and its `ETag`, or `404` (no venue has this id, or the id isn't a UUID) | **Read a venue**, archived ones too. |
| PATCH | `/api/v1/admin/venues/{id}` | `200` with the changed venue and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change some of a venue's fields** (JSON Merge Patch). Needs `If-Match`. |
| POST | `/api/v1/admin/venues/{id}/archive` | `200` with the archived venue and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Archive a venue.** Needs `If-Match`. |
| POST | `/api/v1/admin/venues/{id}/restore` | `200` with the active venue and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Restore an archived venue.** Needs `If-Match`. |
| DELETE | `/api/v1/admin/venues/{id}` | `204` with no body, or `400` / `404` / `412` / `428` | **Delete a venue.** Needs `If-Match`. |
| POST | `/api/v1/admin/venues/{id}/halls` | `201` with the hall, its `ETag` and a `Location` header (`/api/v1/admin/halls/{hall id}`), or `400` / `404` / `409` / `413` / `415` | **Create a hall** in an active venue. |
| GET | `/api/v1/admin/venues/{id}/halls?status=active` | `200` with `{"halls": [...]}`, or `400` (bad `status`) / `404` (no such venue) | **List a venue's halls** of one status, sorted by name, all at once (no paging). |
| GET | `/api/v1/admin/halls/{id}` | `200` with the hall and its `ETag`, or `404` | **Read a hall**, archived ones too. |
| PATCH | `/api/v1/admin/halls/{id}` | `200` with the changed hall and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change some of a hall's fields** (JSON Merge Patch). Needs `If-Match`. |
| POST | `/api/v1/admin/halls/{id}/archive` | `200` with the archived hall and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Archive a hall.** Needs `If-Match`. |
| POST | `/api/v1/admin/halls/{id}/restore` | `200` with the active hall and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Restore an archived hall.** Needs `If-Match`. |
| DELETE | `/api/v1/admin/halls/{id}` | `204` with no body, or `400` / `404` / `412` / `428` | **Delete a hall.** Needs `If-Match`. |
| POST | `/api/v1/admin/halls/{id}/layouts` | `201` with the layout (a `draft`), its `ETag` and a `Location` header (`/api/v1/admin/layouts/{layout id}`), or `400` / `404` / `409` / `413` / `415` | **Create a layout** in an active hall of an active venue. |
| GET | `/api/v1/admin/halls/{id}/layouts?status=active` | `200` with `{"layouts": [...]}`, or `400` (bad `status`) / `404` (no such hall) | **List a hall's layouts** of one status (`draft`, `active`, the default, or `archived`), sorted by name, all at once (no paging). |
| GET | `/api/v1/admin/layouts/{id}` | `200` with the layout and its `ETag`, or `404` | **Read a layout**, archived ones too. |
| PATCH | `/api/v1/admin/layouts/{id}` | `200` with the changed layout and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a layout's name or description** (JSON Merge Patch), as a draft or active. Needs `If-Match`. |
| POST | `/api/v1/admin/layouts/{id}/activate` | `200` with the active layout and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Activate a draft** that has at least one section. Needs `If-Match`. |
| POST | `/api/v1/admin/layouts/{id}/deactivate` | `200` with the layout, a `draft` again, and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Move an active layout back to a draft**, to change its sections and seats. Needs `If-Match`. |
| POST | `/api/v1/admin/layouts/{id}/archive` | `200` with the archived layout and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Archive a layout**, a draft or active. Needs `If-Match`. |
| POST | `/api/v1/admin/layouts/{id}/restore` | `200` with the layout, a `draft` again, and its new `ETag`, or `400` / `404` / `409` / `412` / `428` | **Restore an archived layout**, always as a draft. Needs `If-Match`. |
| DELETE | `/api/v1/admin/layouts/{id}` | `204` with no body, or `400` / `404` / `412` / `428` | **Delete a layout** and its sections and seats. Needs `If-Match`. |
| POST | `/api/v1/admin/layouts/{id}/sections` | `201` with the section, its `ETag` and a `Location` header (`/api/v1/admin/sections/{section id}`), or `400` / `404` / `409` / `413` / `415` | **Create a section** in a draft layout. |
| GET | `/api/v1/admin/layouts/{id}/sections` | `200` with `{"sections": [...]}`, or `404` (no such layout) | **List a layout's sections** in its order (position, then name), all at once. |
| GET | `/api/v1/admin/sections/{id}` | `200` with the section and its `ETag`, or `404` | **Read a section.** |
| PATCH | `/api/v1/admin/sections/{id}` | `200` with the changed section and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a section's name, capacity or position** (JSON Merge Patch) in a draft layout. Needs `If-Match`. |
| DELETE | `/api/v1/admin/sections/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a section** of a draft layout, and its seats. Needs `If-Match`. |
| POST | `/api/v1/admin/sections/{id}/seats` | `201` with `{"seats": [...]}`, the created seats in order, or `400` / `404` / `409` / `413` / `415` | **Create rows of seats** in a seated section of a draft layout, up to 2,000 seats at once, all or none. |
| GET | `/api/v1/admin/sections/{id}/seats` | `200` with `{"seats": [...]}`, or `404` (no such section) | **List a section's seats**, row by row, seat by seat, all at once. |
| DELETE | `/api/v1/admin/sections/{id}/seats?row={label}` | `204` with no body, or `400` / `404` / `409` | **Delete one row** of seats (its label, ignoring case). No `If-Match`. |
| GET | `/api/v1/admin/seats/{id}` | `200` with the seat and its `ETag`, or `404` | **Read a seat.** |
| PATCH | `/api/v1/admin/seats/{id}` | `200` with the changed seat and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a seat** (JSON Merge Patch) in a draft layout. Needs `If-Match`. |
| DELETE | `/api/v1/admin/seats/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a seat** of a draft layout. Needs `If-Match`. |
| POST | `/api/v1/admin/events` | `201` with the event (a `draft`), its `ETag` and a `Location` header, or `400` / `409` / `413` / `415` | **Create an event** in an active layout. |
| GET | `/api/v1/admin/events?status=announced&limit=20&cursor=...` | `200` with one page of events, or `400` (bad `status`, `limit` or `cursor`) | **List events** of one status, by start time, page by page. |
| GET | `/api/v1/admin/events/{id}` | `200` with the event and its `ETag`, or `404` | **Read an event**, of any status. |
| PATCH | `/api/v1/admin/events/{id}` | `200` with the changed event and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a draft event** (JSON Merge Patch). Needs `If-Match`. |
| DELETE | `/api/v1/admin/events/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete an event** that isn't announced yet, with its tickets. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/submit` | `200` with the event (`submitted`) and its new `ETag`, or `404` / `409` / `412` / `428` | **Submit a draft to the venue**: it takes the hall's time slot. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/confirm` | `200` with the event (`confirmed`) and its new `ETag`, or `404` / `409` / `412` / `428` | **Confirm a submitted event** (the venue agrees): its layout is frozen from then on. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/decline` | `200` with the event (a `draft` with its `decline_reason`) and its new `ETag`, or `400` / `404` / `409` / `412` / `415` / `428` | **Decline a submitted event** (the venue says no), with a body `{"reason": "…"}`: back to draft, freeing the slot. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/announce` | `200` with the event (`announced`) and its new `ETag`, or `404` / `409` / `412` / `428` | **Announce a confirmed event** once it is ready (it has tickets, every tier has some, every ticket can be sold and fits its section and the hall): it becomes public. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/reschedule` | `200` with the event (still `announced`, with `rescheduled_at`) and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Reschedule an announced event**: a JSON Merge Patch of its times only. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/withdraw` | `200` with the event (a `draft`) and its new `ETag`, or `404` / `409` / `412` / `428` | **Withdraw a submitted or confirmed event**: back to draft, freeing the slot. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/cancel` | `200` with the event (`cancelled`) and its new `ETag`, or `404` / `409` / `412` / `428` | **Cancel an announced event** that hasn't ended: called off for good, and the slot freed. Needs `If-Match`. |
| POST | `/api/v1/admin/series` | `201` with the series, its `ETag` and a `Location` header, or `400` / `413` / `415` | **Create a series.** |
| GET | `/api/v1/admin/series?limit=20&cursor=...` | `200` with one page of series, or `400` (bad `limit` or `cursor`) | **List series** by name, page by page. |
| GET | `/api/v1/admin/series/{id}` | `200` with the series and its `ETag`, or `404` | **Read a series.** |
| PATCH | `/api/v1/admin/series/{id}` | `200` with the changed series and its new `ETag`, or `400` / `404` / `412` / `413` / `415` / `428` | **Change a series** (JSON Merge Patch). Needs `If-Match`. |
| DELETE | `/api/v1/admin/series/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete an empty series.** Needs `If-Match`. |
| GET | `/api/v1/admin/series/{id}/events?limit=20&cursor=...` | `200` with one page of events, or `400` / `404` | **List a series' events**, of every status, by start time, page by page. |
| POST | `/api/v1/admin/events/{id}/tiers` | `201` with the tier, its `ETag` and a `Location` header, or `400` / `404` / `409` / `413` / `415` | **Create a ticket tier** of an event that isn't announced. |
| GET | `/api/v1/admin/events/{id}/tiers` | `200` with `{"tiers": [...]}`, or `404` (no such event) | **List an event's tiers** in creation order, all at once. |
| GET | `/api/v1/admin/tiers/{id}` | `200` with the tier and its `ETag`, or `404` | **Read a tier.** |
| PATCH | `/api/v1/admin/tiers/{id}` | `200` with the changed tier and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a tier** (JSON Merge Patch) until its event is announced. Needs `If-Match`. |
| DELETE | `/api/v1/admin/tiers/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a tier** with its tickets and prices until its event is announced. Needs `If-Match`. |
| POST | `/api/v1/admin/events/{id}/ticket-types` | `201` with the ticket type, its `ETag` and a `Location` header, or `400` / `404` / `409` / `413` / `415` | **Create a ticket type** of an event that isn't announced. |
| GET | `/api/v1/admin/events/{id}/ticket-types` | `200` with `{"ticket_types": [...]}`, or `404` (no such event) | **List an event's ticket types** in creation order, admin-only ones included, all at once. |
| GET | `/api/v1/admin/ticket-types/{id}` | `200` with the ticket type and its `ETag`, or `404` | **Read a ticket type.** |
| PATCH | `/api/v1/admin/ticket-types/{id}` | `200` with the changed ticket type and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a ticket type** (JSON Merge Patch) until its event is announced. Needs `If-Match`. |
| DELETE | `/api/v1/admin/ticket-types/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a ticket type** and its prices until its event is announced. Needs `If-Match`. |
| POST | `/api/v1/admin/tiers/{id}/prices` | `201` with the price, its `ETag` and a `Location` header, or `400` / `404` / `409` / `413` / `415` | **Price a ticket type in a tier** of an event that isn't announced. |
| GET | `/api/v1/admin/events/{id}/prices` | `200` with `{"prices": [...]}`, or `404` (no such event) | **List an event's prices**, by tier and then ticket type, all at once. |
| GET | `/api/v1/admin/tiers/{id}/prices/{ticket_type_id}` | `200` with the price and its `ETag`, or `404` | **Read a price.** |
| PATCH | `/api/v1/admin/tiers/{id}/prices/{ticket_type_id}` | `200` with the changed price and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a price's amount** (JSON Merge Patch) until its event is announced. Needs `If-Match`. |
| DELETE | `/api/v1/admin/tiers/{id}/prices/{ticket_type_id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a price**: the type is no longer sold in the tier. Needs `If-Match`. |
| POST | `/api/v1/admin/tiers/{id}/seats` | `200` with `{"created": n, "moved": n}`, or `400` / `404` / `409` / `413` / `415` | **Put seats in a seated tier**: one ticket per seat, until its event is announced. |
| POST | `/api/v1/admin/tiers/{id}/seats/remove` | `200` with `{"removed": n}`, or `400` / `404` / `409` / `413` / `415` | **Take seats out of a seated tier**: deletes their tickets of this tier, until its event is announced. |
| PUT | `/api/v1/admin/tiers/{id}/places/{section_id}` | `200` with `{"section_id", "places", "created", "deleted"}`, or `400` / `404` / `409` / `413` / `415` | **Set a standing tier's places** in a standing section: creates or deletes the difference, until its event is announced. No `If-Match`. |
| GET | `/api/v1/admin/tiers/{id}/places` | `200` with `{"places": [...]}`, or `404` / `409` | **List a standing tier's places**, by section in the layout's order, each with the section's capacity. |
| GET | `/api/v1/admin/events/{id}/tickets?tier_id=&section_id=&limit=100&cursor=...` | `200` with one page of tickets, or `400` (bad `limit`, `cursor`, `tier_id` or `section_id`) / `404` | **List an event's tickets** in the layout's order, page by page, of one tier or section if asked. |
| POST | `/api/v1/admin/series/{id}/passes` | `201` with the pass (a `draft`), its `ETag` and a `Location` header (`/api/v1/admin/passes/{pass id}`), or `400` / `404` / `409` / `413` / `415` | **Create a pass** of a series. |
| GET | `/api/v1/admin/series/{id}/passes` | `200` with `{"passes": [...]}`, or `404` (no such series) | **List a series' passes**, of every status, by name, all at once. |
| GET | `/api/v1/admin/passes/{id}` | `200` with the pass and its `ETag`, or `404` | **Read a pass**, of any status. |
| PATCH | `/api/v1/admin/passes/{id}` | `200` with the changed pass and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a draft pass** (JSON Merge Patch). Needs `If-Match`. |
| DELETE | `/api/v1/admin/passes/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a draft pass** with its prices and covered events. Needs `If-Match`. |
| POST | `/api/v1/admin/passes/{id}/prices` | `201` with the price option, its `ETag` and a `Location` header (`/api/v1/admin/pass-prices/{price id}`), or `400` / `404` / `409` / `413` / `415` | **Add a price option** to a draft pass. |
| GET | `/api/v1/admin/passes/{id}/prices` | `200` with `{"prices": [...]}`, or `404` (no such pass) | **List a pass's price options** in creation order, all at once. |
| GET | `/api/v1/admin/pass-prices/{id}` | `200` with the option and its `ETag`, or `404` | **Read a price option.** |
| PATCH | `/api/v1/admin/pass-prices/{id}` | `200` with the changed option and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change a price option** (JSON Merge Patch) of a draft pass. Needs `If-Match`. |
| DELETE | `/api/v1/admin/pass-prices/{id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Delete a price option** of a draft pass. Needs `If-Match`. |
| POST | `/api/v1/admin/passes/{id}/events` | `201` with the row, its `ETag` and a `Location` header (`/api/v1/admin/passes/{id}/events/{event id}`), or `400` / `404` / `409` / `413` / `415` | **Add an event to a draft pass**, with the tier its ticket comes from. |
| GET | `/api/v1/admin/passes/{id}/events` | `200` with `{"events": [...]}`, or `404` (no such pass) | **List the events a pass covers** by start time, all at once. |
| GET | `/api/v1/admin/passes/{id}/events/{event_id}` | `200` with the row and its `ETag`, or `404` | **Read an event of a pass.** |
| PATCH | `/api/v1/admin/passes/{id}/events/{event_id}` | `200` with the changed row and its new `ETag`, or `400` / `404` / `409` / `412` / `413` / `415` / `428` | **Change the tier** a covered event's ticket comes from (JSON Merge Patch). Needs `If-Match`. |
| DELETE | `/api/v1/admin/passes/{id}/events/{event_id}` | `204` with no body, or `400` / `404` / `409` / `412` / `428` | **Take an event out of a draft pass.** Needs `If-Match`. |

### Admin API

The admin routes are one Gin route group under `/api/v1/admin`, so M2 can add authentication to
all of them in one place; until then they have none. A request goes handler → service →
generated queries → Postgres; the handler only translates between HTTP and the service.

A venue is a building (a hall is a room in it, see "Halls" below). It looks like this.
Names are snake_case, optional values are `null` (never left out), times are RFC 3339 in UTC:

```json
{
  "id": "4851a6ac-f32c-4b12-a9d6-465900e510b1",
  "name": "Volkswagen Arena",
  "description": null,
  "address": {
    "line1": "Huzur Mah. Azerbaycan Cad. 1", "line2": null, "city": "Istanbul",
    "region": null, "postal_code": null, "country_code": "TR"
  },
  "location": {"latitude": 41.108934, "longitude": 29.010547},
  "time_zone": "Europe/Istanbul",
  "status": "active",
  "version": 1,
  "created_at": "2026-11-19T22:41:42.814925Z",
  "updated_at": "2026-11-19T22:41:42.814925Z"
}
```

`status` is `active` or `archived`. `version` starts at 1 and grows by 1 with every change; a
response with one venue also sends it as the `ETag` header (`ETag: "1"`).

**Creating a venue:** the request body has the fields from `name` to `time_zone`. `id`, `status`,
`version` and the times are set by the server; sending them is an unknown field. Required:
`name`, `address.line1`, `address.city`, `address.country_code` and `time_zone`; every other
field may be left out or `null`. The service trims surrounding whitespace from text, and optional
text that is empty after trimming is stored as `null`. The rules (checked in `event`, before
Postgres sees the input):

| Field | Rule |
|---|---|
| `name`, `address.line1`, `address.line2` | at most 200 characters |
| `description` | at most 5000 characters |
| `address.city`, `address.region` | at most 100 characters |
| `address.postal_code` | at most 20 characters |
| `address.country_code` | two capital letters (the shape of an ISO 3166-1 alpha-2 code; whether the code is assigned is not checked) |
| `location` | both `latitude` (-90 to 90) and `longitude` (-180 to 180); 6 decimals are kept |
| `time_zone` | a name in the IANA time zone database, e.g. `Europe/Istanbul` (the binary embeds the database, `time/tzdata`) |

A venue has no capacity: each hall has its own, since that is the room's limit.

The body is read strictly: `Content-Type` must be `application/json`, the body at most 64 KiB, one
JSON object with no unknown fields (a typo like `nmae` is an error, not ignored) and nothing
after it.

**Listing venues:** `GET /api/v1/admin/venues` returns the venues of one status sorted by name (in
the database's collation), venues with the same name by id. The answer is one page:

```json
{"venues": [{"id": "...", "name": "Arena", "version": 3, ...}, ...], "next_cursor": "eyJuYW1lIjoiQ2x1YiIsImlkIjoi..."}
```

| Query parameter | Meaning |
|---|---|
| `status` | `active` (the default) or `archived` |
| `limit` | venues per page, 1 to 100; default 20 |
| `cursor` | where the page starts: the `next_cursor` of the previous page (sent with the same `status`); without it, the first page |

To read every venue, request pages until `next_cursor` is `null`. It is `null` on the last page,
also when that page is exactly full, so a client never gets an empty page at the end. An empty
list is `{"venues": [], "next_cursor": null}`. A list has no `ETag`; each venue's `version` is in
the body, ready for an `If-Match`.

The cursor is opaque: clients pass it back unchanged and never build one. Inside it are the name
and id of the previous page's last venue (base64url JSON), so the next page starts right after
that venue (keyset pagination). Venues added or deleted meanwhile don't shift the pages, and a
cursor still works after its venue was renamed or deleted. There is no total count. Unknown query
parameters are ignored.

**Changes need `If-Match` (optimistic locking).** PATCH, archive, restore and DELETE must send the
`ETag` the client last read, meaning "only if the venue is still that version":

```
GET   /api/v1/admin/venues/{id}             →  200, ETag: "3"
PATCH /api/v1/admin/venues/{id}  If-Match: "3"  →  200, ETag: "4"
PATCH /api/v1/admin/venues/{id}  If-Match: "3"  →  412: someone (here: the request above) changed it
```

| `If-Match` | Answer |
|---|---|
| the current version, e.g. `"3"` | the change is made; the response has the new `ETag` |
| an older (or never issued) version | `412 Precondition Failed`, nothing changes: read the venue again and redo the change on the new values |
| missing, or `*` ("any version") | `428 Precondition Required`: a change must name the version it is based on |
| not one ETag as the API sends it: `3` without quotes, a weak `W/"3"`, a list `"3", "4"` | `400 Bad Request` |

So two admins editing the same venue can't silently overwrite each other: whoever saves second
gets a 412 and sees the first one's change before saving again. (Inside the server, the read and
write of one change also run in one transaction with the row locked, so two requests at the same
instant can't both pass the version check.)

**Changing a venue:** `PATCH /api/v1/admin/venues/{id}` with `If-Match` and a JSON Merge Patch
(RFC 7396), sent as `Content-Type: application/merge-patch+json` or `application/json`. The body
has the create body's fields, any subset of them:

| In the body | Effect |
|---|---|
| a field left out | kept as it is |
| `"field": null` | cleared; for a required field (`name`, `address.line1`, ...) that is reported as "is required" |
| `"field": value` | set |
| `"address": {...}`, `"location": {...}` | merged: only the fields inside are changed, e.g. `{"address": {"city": "Ankara"}}` keeps the rest of the address |
| `"address": null` | clears the whole address, so its required fields are reported |

```json
{"name": "Volkswagen Arena Istanbul", "description": null, "address": {"city": "Ankara"}}
```

The body is read as strictly as a create body (unknown fields, wrong types; `status` and
`version` are unknown fields too), and the changed venue must pass every create rule; otherwise
nothing is stored. A location must end up with both coordinates or neither, so
`{"location": {"latitude": 41.1}}` on a venue without a location is a 400. An archived venue
can't be changed (409); restore it first. The answer is `200` with the venue as stored. Every
successful PATCH raises the version and sets `updated_at`, even `{}`.

**Archiving and restoring:** `POST /api/v1/admin/venues/{id}/archive` and `.../restore`, with
`If-Match` and no body. Archiving keeps the venue for history (past events point at it) but
hides it from the default list and closes it to changes; restoring makes it active again. Each
raises the version. Archiving an archived venue, or restoring an active one, is a 409, and so is
archiving one while an upcoming event is held in it (see "Events and the venue tree" below).

**Deleting a venue:** `DELETE /api/v1/admin/venues/{id}` with `If-Match` answers `204 No
Content`; a venue that doesn't exist (also one just deleted) is a `404`. Active and archived
venues can be deleted while nothing uses them; a venue any event is in, a draft too, can only be
archived (409). The venue's halls, their layouts and sections are deleted with it, by the
database (`ON DELETE CASCADE`).

**Creating a hall:** `POST /api/v1/admin/venues/{id}/halls` with a body such as
`{"name": "Turkcell Stage", "description": "Entrance through Gate B.", "capacity": 2500}`.
`name` is required (at most 200 characters), `description` is optional (at most 5000), and
`capacity` is optional (a whole number from 1 to 2147483647; leave it out or send `null` if it
isn't known). Text is trimmed and blank optional text is stored as `null`, as for venues. The
answer is `201` with the hall (`id`, `venue_id`, `name`, `description`, `capacity`, `status`
`active`, `version` 1, `created_at`, `updated_at`), its `ETag`, and a `Location` of
`/api/v1/admin/halls/{hall id}`. The body is checked first (400). Then, in one transaction, the
venue is read with a shared lock (`FOR SHARE`): an unknown venue is a 404 and an archived one a
409. The lock keeps the venue from being archived until the hall is committed, while other halls
can still be created in it at the same time. A name that another active hall of the venue has,
ignoring case, is a 409. The database's unique index decides this, so of two requests with one
name at the same moment, exactly one wins.

**Halls:** a hall is nested under its venue only to create it and to list the venue's halls
(`/venues/{id}/halls`); after that it is named by its own id, without its venue
(`/halls/{id}`), so a client needn't know the venue and can't name a hall with the wrong one.
Reading, changing, archiving, restoring and deleting a hall work as for venues: the `ETag` is
the version, every change needs `If-Match` (428 / 412), PATCH is a JSON Merge Patch (`null`
clears `description` or `capacity`; a hall never moves to another venue, so `venue_id` is an
unknown field), and an archived hall can't be changed or archived again (409), only restored.
Renaming onto, or restoring onto, a name another active hall of the venue has meanwhile taken is
a 409. **The list** (`GET /venues/{id}/halls?status=active`) has every hall of that status at
once, sorted by name ignoring case, as `{"halls": [...]}` (`[]` when there are none); `status`
is `active` (the default) or `archived`. A venue has only a few halls, so there is no paging; the
body is an object so paging could be added without breaking clients.

**A hall of an archived venue counts as archived**, whatever its own status says: it can be
read, listed and deleted, but PATCH, archive and restore are a 409 ("venue is archived: restore
it first"), even when `If-Match` is also out of date: the ETag covers only the hall's own
values (archiving the venue doesn't change it), so reading the hall again wouldn't help. Its own
status isn't written when the venue is archived, so restoring the venue brings back exactly the
halls that were active before. **Deleting a hall** (`204`) also deletes
its layouts, their sections and seats; a hall any event is in can only be archived (409).

**Layouts** are nested the same way, one level down: `POST /halls/{id}/layouts` creates one and
`GET /halls/{id}/layouts` lists them; after that a layout is named by its own id
(`/layouts/{id}`). Reading, changing, archiving and deleting a layout work as for halls (`ETag`,
`If-Match`, JSON Merge Patch with `null` clearing `description`; `hall_id` and `status` are
unknown fields). What differs is the status, three of them:

```
draft ──activate──> active ──deactivate──> draft        draft or active ──archive──> archived ──restore──> draft
```

- **A new layout is a `draft`** (version 1): it is set up over many requests and no event can use
  it yet. **Activate** makes it `active`, so events can be created in it; it needs at least one
  section (409 "layout has no sections: add one before activating it") and a seat in every seated
  section (409 "layout has seated sections without seats: add seats to Balcony, … before
  activating it", naming them), and activating an active layout is a 409 "layout is already
  active".
- **Sections and seats change only while the layout is a draft** (M1 steps 6d and 7), so an
  active layout is always one that passed activate's checks. **Deactivate** takes an active
  layout back to a draft to change them, and activate checks it again; deactivating a draft is a
  409 "layout is not active". A layout with an event past the draft stage can't be deactivated
  (see "Events and the venue tree" below).
- **Archive** works from a draft or an active layout. **Restore** always brings a layout back as
  a `draft`, whatever it was before: it is offered for events again only after a deliberate
  activate, which runs its checks again. An archived layout can't be changed, activated or
  archived again (409 "layout is archived: restore it first").
- **PATCH** changes a draft's or an active layout's name and description; they are labels, and
  what an event sells is in the sections.
- **The list** has one status at a time (`?status=draft`, `active`, the default, or `archived`),
  sorted by name ignoring case, as `{"layouts": [...]}`.

**A layout of an archived hall, or of a hall of an archived venue, counts as archived**, as a hall
of an archived venue does: it can be read, listed and deleted, but every change is a 409 ("hall
is archived: restore it first", or "venue is archived: restore it first", which comes first when
both are, since the hall can't be restored before its venue), whatever `If-Match` says. A name
another layout of the hall has (ignoring case; drafts and active layouts count, archived ones
don't) is a 409 on create, rename and restore, decided by the unique index as for halls. Every
change locks the venue and then the hall with shared locks (`FOR SHARE`), then the layout (`FOR
UPDATE`), the parent before the child. **Deleting a layout** (`204`) also deletes its sections and
their seats; a layout any event is in can only be archived (409).

**Sections** are nested one level further: `POST /layouts/{id}/sections` creates one and `GET
/layouts/{id}/sections` lists them; after that a section is `/sections/{id}`. A section has no
status (it is part of its layout's definition), but its own version: the `ETag`, `If-Match`
(428 / 412) and JSON Merge Patch work as for layouts, and changing a section doesn't change the
layout's version.

- **The body** is `{"name", "kind", "capacity", "position"}`. `kind` is `seated` (it will have
  seats, M1 step 7) or `standing` (general admission), chosen at creation and never changed:
  PATCH doesn't accept it (`unknown field "kind"`); to change it, delete the section and create
  another. A standing section needs a `capacity` (1 or more); a seated one has none, since its
  seats are its capacity (null in responses). The name is at most 100 characters and unique in
  the layout ignoring case; every section counts, whatever its kind (409 "another section of this
  layout already has this name").
- **`position`** orders the layout's list (1 first): without one a new section goes after the
  last one; PATCH can move a section, one at a time. Positions aren't unique (equal ones are
  listed by name) and are at most 10,000.
- **Only a draft layout's sections change.** Create, PATCH and DELETE on an active layout are a
  409 "layout is active: deactivate it first", so an active layout is always one that passed
  activate's checks (an active layout can't lose its last section). An archived layout, hall or
  venue is the 409 of the topmost one, before the version is checked. Reading and listing work
  whatever the status. Unlike deleting a hall or a layout, **deleting a section** needs a draft
  layout too; its seats are deleted with it.
- Every change locks the venue, the hall and the layout with shared locks (`FOR SHARE`) and then
  the section (`FOR UPDATE`): two admins can change different sections of one draft at the same
  time, while activating the layout waits for them and a change that comes after an activation is
  refused.

**Seats** belong to a seated section, created a row at a time: `POST /sections/{id}/seats` with
`{"rows": [...]}`. Each row has a `label` and a `position`, and its seats in one of two ways:

```json
{"rows": [
  {"label": "A", "position": 1, "range": {"from": 1, "to": 20}, "aisle": [1, 20]},
  {"label": "B", "position": 2, "seats": [
    {"label": "1", "position": 1, "type": "wheelchair"},
    {"label": "4", "position": 4, "restricted_view": true, "view_note": "Pillar"}
  ]}
]}
```

- **`range`** makes seats `from` to `to`, each labelled and positioned by its number, all
  `standard`; `aisle` lists the seat positions next to an aisle. **`seats`** gives each seat on
  its own, for what a range can't say: a `type` (`standard`, the default, `wheelchair` or
  `companion`), `restricted_view` with an optional `view_note` (only with a restricted view),
  `aisle`, labels like "12A", gaps.
- **Positions give the order** (rows and seats in a row, 1 first, from the stage's view; gaps are
  aisles or missing seats), since labels don't sort ("10" before "9"). Labels are 1 to 10
  characters, positions 1 to 10,000.
- **All or none, in one statement.** A request creates at most 2,000 seats (a large stadium block
  has about 1,000), and its body may be up to **512 KiB** instead of the usual 64 KiB, since seats
  given one by one take up to about 200 bytes each. Every problem of the rows is reported at once,
  with its path (`rows[1].seats[0].type`), including two seats of the request at one place or with
  one pair of labels. A seat the section already has at one of the positions, or with one of the
  labels (ignoring case), is a 409 and stores nothing.
- The answer is `201` with `{"seats": [...]}`, the created seats in the section's order, each with
  its `version`; there is no `Location` or `ETag`, since there are many. `GET
  /sections/{id}/seats` lists all of a section's seats (no paging: a seat map needs them at once).
- **One seat** is `/seats/{id}`: `GET`, `PATCH` (JSON Merge Patch of `row_label`, `seat_label`,
  `row_position`, `seat_position`, `type`, `restricted_view`, `view_note`, `aisle`; `If-Match`)
  and `DELETE` (`If-Match`). In a PATCH only `view_note` can be `null` (it clears the note); `null`
  for any other field is a 400 "must not be null; leave it out to keep it", so a seat's type or
  flags never change silently, and an empty `type` is a 400 too (only a new seat's type defaults
  to `standard`). **A row** is deleted at once: `DELETE
  /sections/{id}/seats?row=A` (its label, ignoring case; `204`, or `404` "row not found in this
  section"), without `If-Match`, since it names a row, not one seat's version.
- As for sections, seats change only while the layout is a draft (409 "layout is active:
  deactivate it first"), and a standing section has no seats (409 "section is standing: it has a
  capacity, not seats", also for its list: an empty list would read as "no seats yet"). Every change locks the venue, the hall, the layout and
  the section with shared locks, then the seat (`FOR UPDATE`) when it changes one.

**Events** (M1 step 8; their lifecycle is step 10, below) live at `/events`, not
under their layout: they are looked for by date and status across venues, and a draft can move
to another layout. The body names the layout:

```json
{"layout_id": "…", "series_id": null, "name": "Duman",
 "description": "The 2027 tour.",
 "starts_at": "2027-03-14T20:00:00+03:00", "ends_at": "2027-03-14T23:00:00+03:00",
 "doors_open_at": "2027-03-14T19:00:00+03:00",
 "hall_reserved_from": null, "hall_reserved_until": null,
 "on_sale_at": "2027-03-01T10:00:00+03:00", "off_sale_at": null,
 "currency": "TRY", "per_customer_limit": 6}
```

- **Times are RFC 3339 with their offset** ("2027-03-14T20:00:00+03:00"; one without is a 400
  "must be a time like …"), so an instant never depends on the server's time zone. Responses give
  every time in UTC (`Z`), to the microsecond, as stored; a client shows them in the venue's time
  zone.
- **The rules** (every problem at once, field by field, as the table's CHECKs have them): the
  start is in the future; the end after the start; the doors open at the start or before; the
  hall is reserved from at the doors (or the start) or before, until the end or after; sales open
  before the start and close after they open, at the end at the latest; `currency` is three
  capital letters (ISO 4217's shape); `per_customer_limit` is 1 or more. On PATCH the start must
  be in the future only if it changes, so a draft whose date has passed can still be renamed.
- **The layout must be active**, in an active hall and venue: a draft layout is a 409 "layout is
  not active", an archived one the 409 of the topmost archived level. A `layout_id` no layout has
  is a 400 (`layout_id`: "no layout has this id"): the body names it, so it is the body's
  problem, not a missing resource. The hall is the layout's (`hall_id` is an unknown field), and
  the layout's tree is locked with shared locks while it is checked, so it can't be deactivated or
  archived before the event is stored.
- **Two drafts can be on the same evening**: a draft doesn't take the hall's time slot (only
  submitted, confirmed and announced events do, M1 step 10).
- **Only drafts change here** (409 "event is not a draft: once submitted it changes through its
  lifecycle"); a draft can move to another active layout, whose hall it then takes, unless it has
  tickets (409: they are in the old layout's sections; see "What tickets block" below). `status` is an
  unknown field: it changes only through the lifecycle's requests (see "The event lifecycle" below).
- **Delete** works until the event is announced, since nothing is sold before; an announced (or
  cancelled) event is a 409 "event is announced: cancel it instead".
- **The list** has one status at a time (`announced`, the default, like `active` for venues;
  `draft`, `submitted`, `confirmed`, `cancelled`), by start time, in pages with a `next_cursor`
  like the venue list.

**The event lifecycle** (M1 steps 10 and 11) moves an event through its statuses, one request per step,
each a `POST` without a body to `/events/{id}/{step}` with `If-Match`, answered `200` with the
event as stored and its new `ETag`:

```
draft --submit--> submitted --confirm--> confirmed --announce--> announced --reschedule--> announced
announced --cancel--> cancelled
draft <--decline-- submitted
draft <--withdraw-- submitted, confirmed
```

- **The status table** (`event_lifecycle.go`) is the whole state machine in one place: each step,
  the statuses it starts from and the one it leads to. Any other step is a 409 "can't submit an
  event with status confirmed" (the step and the current status): `submit`, `confirm`, `decline`,
  `withdraw`, `announce`, `reschedule` and `cancel`. Cancelled is final.
- **Each step is a compare-and-set update** that names the status it moves from and the version,
  with the event locked, so of two requests at the same moment only one acts; the other gets 412
  or the 409 above. The table's CHECKs keep the step times (`submitted_at`, `confirmed_at`, …) in
  line with the status.
- **Submit** sends a draft to the venue and takes the hall's time slot. Its layout must be active
  in an active hall and venue, as for a new event (the same 409s), and locked the same way, so it
  can't be deactivated or archived meanwhile. The start must not have passed (409 "event has
  started: a date that has passed can't be submitted, confirmed, announced or rescheduled"). A decline's reason
  is cleared. **The slot is decided by the update itself**: `events_no_overlap_in_hall` counts
  submitted, confirmed and announced events, so an overlapping one is a 409 "another event holds the hall at this time:
  choose another time, or withdraw that event", and of two submits for one evening the second
  waits for the first and is then refused, however close together they come.
- **Withdraw** takes a submitted or confirmed event back to draft, at the organizer's request: its
  `submitted_at` and `confirmed_at` are cleared, and it frees the slot (and its layout, once no
- **Confirm** is the venue agreeing to a submitted event: it gets its `confirmed_at`, keeps the
  slot, and its layout is frozen from then on (it can't be deactivated; a copy changes it, step
  11). A start that has passed is the same 409 as for submit. It locks the venue (`FOR SHARE`)
  and then the event: a confirmed event fixes the venue's address, location and time zone, so a
  confirm and a change of those wait for each other instead of both going through. Nothing else
  above the event is locked: a submitted event already keeps its layout from being deactivated or
  archived.
- **Decline** is the venue saying no to a submitted event, with a body `{"reason": "The hall is
  booked for maintenance"}` (required, trimmed, at most 2000 characters; 400 otherwise): the
  event goes back to draft with the reason in `decline_reason`, for the organizer, and frees the
  slot. The next submit clears the reason. A confirmed event isn't declined; its organizer
  withdraws it.
- **Announce** makes a confirmed event public (`announced_at`); single tickets sell between
  `on_sale_at` and `off_sale_at` once bookings exist (M3). It locks the layout's tree like submit
  (the layout must still be active) and then the event, refuses a start that has passed (the same
  409), and checks that the event is ready, listing **every** problem at once in one 409 "event
  isn't ready to announce: …", e.g. "tiers without tickets: Empty; tiers without a price: VIP, Box;
  pass_only tiers no pass uses: Quota; Floor holds 200 but has 300 tickets; the hall holds 250 but
  the event has 300 tickets":
  - the event has tickets ("no tickets: give its tiers seats or places", which also covers an event
    without tiers), and every tier has some ("tiers without tickets: …"): an empty tier would show
    with nothing to buy. "Announce now, sell later" is what `on_sale_at` is for: the inventory is
    ready when the event goes public, and sales open at that time;
  - every tier sold as single tickets (`single` or `shared`) has at least one price;
  - every `pass_only` tier is used by a pass (its tickets can't be sold otherwise);
  - each standing section's tickets, of all tiers together, fit its capacity (places are checked
    when given, but a capacity lowered later in a layout set back to draft is found here);
  - all the event's tickets fit the hall's capacity, when the hall has one.

  The checks run with the event locked, so a tier, price or ticket changed at the same moment is
  either seen or waits. They hold at the moment of announcing; a draft pass dropping a `pass_only`
  tier, or a hall's capacity lowered afterwards, is for the edit rules after announcing (step 11).
- **Reschedule** changes an announced event's times; it stays announced, gets `rescheduled_at`,
  and its tickets stay valid for the new date (whether customers may ask for a refund instead is
  M7's refund policy). The body is a JSON Merge Patch of the times only (`starts_at`, `ends_at`,
  `doors_open_at`, `hall_reserved_from`, `hall_reserved_until`, `on_sale_at`, `off_sale_at`): only
  those sent change, null clears an optional one, and any other field is a 400 (an announced event
  changes nothing else this way). The new times follow the draft rules (every problem at once, 400
  per field) and the new start must be in the future; an event that has started is the same 409 as
  for submit. **Sales that have opened stay open**: once `on_sale_at` has passed (or was null, sales
  opening at the announcement) it can't change (400 `on_sale_at`: "sales have opened: it can't
  change"); `off_sale_at` can always change, to close sales in line with the new date. The new time
  is checked against the hall's other events by the update itself, as for submit (409 "another
  event holds the hall at this time…"). Times that change nothing store nothing and return the
  event as it is. Only the event is locked. From M2 the venue manager agrees to the new date.
- **Cancel** calls off an announced event (M1 step 11): it becomes `cancelled` with `cancelled_at`,
  for good, and frees the hall's slot (cancelled events don't hold one), so another event can be
  submitted for the evening and the hall or venue archived once no upcoming events are left. Only
  an announced event is cancelled; one that isn't announced yet is withdrawn or deleted instead.
  **An event can be cancelled until it ends**, a show stopped halfway too; once its end has passed
  it took place (409 "event has ended: it took place and can't be cancelled"). Its tickets stay, as
  history; from M3 a cancelled event sells nothing, and its bookings are refunded in M7. Only the
  event is locked: the rules that count events past the draft stage (a frozen layout, the venue's
  place) count a cancelled event as they counted it announced. There is no reason field: the
  schema has none, and customers are told by the refund flow (M7).
  other event of it is past draft). An announced event is cancelled instead (step 11).

**Series** (M1 step 8) group events shown as one production (a film's showings, a season's home
matches). A series is in no venue and has no status: `{"name": "Hamlet", "description": null}`,
with a name of up to 200 characters that needn't be unique, and an optional description.

- **An event's `series_id` says which series it is in.** `POST /events` takes it (optional). In
  `PATCH /events/{id}`, leaving it out keeps the series, `null` takes the event out, and an id
  moves it there; an id no series has is a 400 (`series_id`: "no series has this id"). Only drafts
  change, so for now only a draft joins or leaves.
- **`GET /series/{id}/events`** lists its events of every status at once, by start time, in the
  shape and pages of `GET /events`; an empty series gives an empty list, an unknown one a 404.
- **`GET /series`** lists every series by name, ignoring case, in pages.
- **Only an empty series is deleted.** The foreign keys decide, not a check before the delete: when
  an event joins at the same moment, either the join commits first and the delete is a 409, or the
  delete does and the join is the 400 above.

**Ticket tiers** (M1 step 9) are an event's price levels: where a ticket is. A tier names no
section: what it sells is its tickets (below), each in a section, so a tier can cover
several sections and a section can be split between tiers.

```json
{"name": "VIP", "description": null, "kind": "seated", "per_customer_limit": 4, "sold_as": "seat", "sold_via": "single"}
```

- **`kind`** (`seated` or `standing`) is fixed at creation: in PATCH it is an unknown field.
- **`sold_as`** is `seat` (the default) or `section` (boxes and tables, sold whole: see "Tiers sold
  as whole sections" below). It changes only while the tier has no tickets (409). In PATCH, `null`
  is refused rather than meaning the default.
- **`sold_via`** says who sells the tier's tickets: `single` (the default: single tickets, at the
  tier's prices), `pass_only` (only through passes: a pass's quota, which single tickets can't take)
  or `shared` (both, from one pool). Passes are built in M1 step 9b. A `pass_only` tier has **no
  prices of its own**, since the pass's price applies: a tier with prices can't become `pass_only`
  (409; delete them first, or use `shared`), and a `pass_only` tier can't be priced (409). A tier a
  pass uses can't go back to `single` (409); switching between `pass_only` and `shared` is fine. A
  tier sold as whole sections must be `single` (400): a pass takes one ticket per event, which would
  split a table. In PATCH, `null` is refused rather than meaning the default.
- **Names** (up to 100 characters) are unique in the event, ignoring case.
- **Tiers change until the event is announced** (draft, submitted or confirmed); from then on, and
  once cancelled, a change is a 409, before the version is checked. Each change locks the event and
  then the tier, so an announcement can't pass it.

**Ticket types** (M1 step 9) are who a ticket is for in one event: where it is is the tier. A
ticket has no type; the customer picks one when booking (M3), and a type's prices say
what it costs in each tier.

```json
{"name": "Student", "description": "With a valid student ID, shown at the entrance", "visibility": "public"}
```

- **`visibility`** is `public` (the default: customers can pick it) or `admin` (only admins, e.g. a
  "Comp" type for a hold's guests). In PATCH, `null` is refused rather than meaning the default.
  The admin list shows both.
- **Names** (up to 100 characters) are unique in the event, ignoring case.
- **Deleting a type deletes its prices.** Nothing else refers to a type until bookings exist (M3).
- **Types change until the event is announced**, with the same lock and 409 as tiers.

**Prices** (M1 step 9) are the matrix between tiers and ticket types: what one type costs in one
tier. A price has no id: it is named by both, at `/tiers/{id}/prices/{ticket_type_id}`. A type
without a price in a tier isn't sold there.

```json
{"ticket_type_id": "…", "amount": 45000}
```

- **`amount`** is in minor units of the event's currency (`45000` is 450.00 TRY), a whole number
  from 0 (free) to 99,999,999, Stripe's limit for one amount. It is required: left out or `null`,
  it is a 400, never a free ticket. Only the amount changes; a price for another type is another
  price.
- **`ticket_type_id`** must be a type of the tier's event; another event's, or none, is a 400 on the
  field, like an unknown `layout_id`. A pair that already has a price is a 409.
- **A `pass_only` tier has no prices** (409): the pass's price applies. Its `sold_via` is read again
  once the event is locked, so a tier switched to `pass_only` while the request waited is refused.
- **`GET /events/{id}/prices`** lists the whole matrix row by row: by tier, then by ticket type, each
  in creation order.
- **An event with prices keeps its currency** (409 on `PATCH /events/{id}`): the amounts are in it.
- **Deleting a tier or a ticket type deletes its prices.** Prices change until the event is
  announced, with the same lock and 409 as tiers.


**Seats in a tier** (M1 step 9) are what a seated tier sells: putting a seat in a tier creates its
ticket, one row of `tickets` for this event, seat and tier. A seat without a ticket isn't on sale.
`POST /tiers/{id}/seats` names the seats two ways, which add up:

```json
{"section_ids": ["<Block 101>"], "seat_ids": ["<102 A-1>", "<102 A-2>"], "move": false}
```

The answer is `200` with `{"created": 6, "moved": 0}`. In one transaction, with the event locked:

1. The tier must be seated (a standing tier is a 409, refused before the event's lock is awaited:
   a tier's kind never changes), and its event not announced (409). A tier deleted while the
   request waits for the event's lock is a 404: the tier is read again once the event is locked.
2. The event's layout must be active, with its hall and venue not archived (409); it is locked
   `FOR SHARE`, so it stays active until the commit.
3. Every id must be a seated section, or a seat, of the event's layout: the others are named in a
   400 on `section_ids` / `seat_ids`, both at once.
4. At most 50,000 seats in one request (400).
5. A seat already in **another** tier refuses the whole request (409, naming up to 10), unless
   `"move": true`: then its ticket moves to this tier.
6. One ticket is created per seat that has none, in one `INSERT … SELECT` from `seats`. A seat
   already in this tier is left alone, so a repeated request creates nothing.

A seat is in at most one tier of an event (one ticket per seat and event, a unique index). Two
requests for the same seats at once queue on the event's lock: one wins, the other sees its
tickets. **Deleting a tier deletes its tickets**, and **deleting a draft event deletes all of its
tickets**, first, since tickets have no `ON DELETE`.

**Taking seats out of a tier** is `POST /tiers/{id}/seats/remove`, with the same selection and no
`move`: `{"section_ids": [...], "seat_ids": [...]}`. It deletes the selected seats' tickets **of
this tier** and answers `200` with `{"removed": n}`; selected seats in another tier, or in none,
are left alone, so a repeated request removes nothing. Its checks are those of adding without the
layout's: the tier seated, the event locked and not announced, the ids the layout's, at most
50,000 seats. The layout needn't be active, since removing is how a draft event's seats are freed
before its layout changes. It is a `POST` action rather than `DELETE /tiers/{id}/seats` because
the selection is a JSON body, which many clients and proxies drop from a `DELETE`.

**Places in a standing tier** are what a standing tier sells: a number of places in a standing
section, one ticket per place, with no seat. `PUT /tiers/{id}/places/{section_id}` **sets** the
number, `{"places": 500}`, and creates or deletes the difference: the answer is `200` with
`{"section_id": "…", "places": 500, "created": 500, "deleted": 0}`. The same request again
changes nothing, and `0` takes all the tier's places there away (the newest go first when
lowering). One row per place means buyers of standing places in M3 lock different rows instead of
queuing on one counter. In one transaction, with the event locked:

1. The tier must be standing (409), refused before the event's lock is awaited, and the event
   not announced (409). A tier deleted while the request waits is a 404, as for seats.
2. The section must be a standing section of the event's layout: unknown or of another layout is
   a 404, seated a 409. `places` is required and 0 or more (400).
3. **Raising** the number needs the layout active (409), locked `FOR SHARE` so the section's
   capacity can't change until the commit; the capacity is read again under that lock. **All the
   event's tiers together must fit the capacity**: with 300 of the Floor's 500 in Pit, General
   Admission can have at most 200 (409, saying so). Lowering needs no active layout.
4. At most 50,000 places created or deleted in one request (400): a larger standing section is
   set in steps.

`PUT` has no `If-Match`, since tickets have no version: the event's lock puts concurrent changes
in order, and two tiers asking for the last places at once can't both get them. `GET
/tiers/{id}/places` lists the tier's places by section, in the layout's order, with each
section's capacity: `{"places": [{"section_id": "…", "section_name": "Floor", "capacity": 500,
"places": 300}]}`.

**Tiers sold as whole sections** (`"sold_as": "section"`: boxes, tables, a standing box for 10)
use the same endpoints, with two more rules. Booking a whole section comes in M3.

- **A seated one is given, and gives back, whole sections only:** `section_ids`, never `seat_ids`
  (400 on `seat_ids`, adding or removing). Removing a single seat would leave a seat of the table
  free for another tier.
- **A section sold whole isn't shared with another tier.** After writing, and before the commit,
  the request checks the sections it touched: a section with tickets in two tiers, one of them
  sold as whole sections, refuses the whole request (409, naming up to 10, each with its tiers).
  So a seat tier can't take one seat of a box, even with `"move": true`, nor a seat added to the
  box later that has no ticket yet; but it can take the whole box with `section_ids` and `"move":
  true`, which then is no longer sold whole. In a standing section, a tier sold whole and another
  tier can't both have places. Only the event's own tickets count: another event in the same
  layout can sell the box per seat.
- **`sold_as` is read again once the event is locked:** it can change while the tier has no
  tickets, so a tier switched to `section` while the request waited refuses single seats.

**What tickets block.** A ticket names its event's section and seat, so a draft event's tickets
keep them in place (an event past the draft stage keeps its whole layout from changing already):

| What | Refused while | 409 |
|---|---|---|
| Deleting a section (in a draft layout) | an event has tickets in it, seats or standing places | "section has tickets: take its seats or places out of the events' tiers first" |
| Deleting a seat, or a row of seats | an event has a ticket for one of them | "seats with tickets can't be deleted: take them out of the events' tiers first" |
| Moving a draft event to another layout | the event has tickets | "event has tickets: take them out of its tiers before moving it to another layout" |

The deletes are refused by the tickets' foreign keys (`tickets_section_id_fkey`,
`tickets_seat_id_fkey`), recognised by name: Postgres locks the rows it checks, so a ticket
created at the same time can't slip past. The move is checked with the event locked, as tickets
are only created with it locked. Deactivating a layout stays allowed while a draft has tickets
in it, so a private draft can't block the venue; a section's capacity lowered below a draft's
places is found when the event is announced (see "The event lifecycle").

**Listing an event's tickets** is `GET /events/{id}/tickets`, for any status: what the event
offers, one ticket per seat or standing place, in the layout's order (sections by position and
name, then rows and seats by position, not by label; a standing section's places by id):

```json
{"tickets": [{"id": "…", "kind": "seated", "status": "available", "tier_id": "…", "tier_name": "Stalls",
  "section_id": "…", "section_name": "Block 101", "seat_id": "…", "row_label": "A", "seat_label": "1"},
  {"id": "…", "kind": "standing", "status": "available", "tier_id": "…", "tier_name": "Pit",
  "section_id": "…", "section_name": "Floor", "seat_id": null, "row_label": null, "seat_label": null}],
 "next_cursor": "…"}
```

| Query parameter | Meaning |
|---|---|
| `tier_id` | only this tier's tickets; a tier of another event finds none |
| `section_id` | only this section's tickets; with `tier_id`, both must match |
| `limit` | tickets per page, 1 to 500; default 100 (a ticket is a small row, and a stadium has tens of thousands) |
| `cursor` | the `next_cursor` of the previous page, sent with the same filters; without it, the first page |

The pages work like the venues' (keyset, an opaque cursor, no total count, `null` on the last
page). `status` is `available`, `held` (an admin hold) or `killed` (off sale for good); whether a
ticket is sold comes with bookings in M3. A ticket has no price of its own: the price depends on
the ticket type the customer picks, so it is in `GET /events/{id}/prices`. Parameters that
can't be read (a `limit` that isn't a number, a `cursor` that isn't a `next_cursor`, an id that
isn't a UUID) are one `400` naming each; a `limit` outside 1 to 500 is a `400` too, and an
unknown event a `404`. It reads without locks, so a page shows what was true when it was read.

**Passes** (M1 step 9b) are products of a series that grant one ticket in each of several of its
events: a festival's 3-day pass, a season ticket. A pass has no inventory of its own: each of its
tickets will come from a tier of a covered event (still to come in step 9b), so passes and single tickets can't
oversell each other. `POST /series/{id}/passes` creates a draft:

```json
{"name": "Season ticket", "description": null, "kind": "seated", "seat_selection": "same_seat",
 "currency": "TRY", "per_customer_limit": 4, "on_sale_at": "2027-06-01T10:00:00+03:00"}
```

- **`name`** is required (at most 100 characters) and unique in the series, ignoring case (409);
  **`description`** is optional (at most 2,000).
- **`kind`** (`seated` or `standing`) is the kind of the tiers its tickets come from. A seated pass
  needs **`seat_selection`**: `same_seat`, one seat picked once for every event (a season ticket),
  or `per_event`, a seat in each event; a standing pass has none (400 if sent). Both are chosen at
  creation: in `PATCH` they are unknown fields (400). Delete the pass and create another instead.
- **`currency`** is required, like an event's, and its events must be sold in it. It changes only
  while the pass has no price options and covers no events (409, see "What passes block").
- **`per_customer_limit`** (optional, at least 1) and **`on_sale_at`** (optional, RFC 3339, stored
  in UTC to the microsecond) are kept for booking (M3).
- **`status`** is `draft` until the pass lifecycle (M1 step 11) announces or cancels it; the
  response also has `announced_at` and `cancelled_at`, `null` until then. Only a draft is changed
  (409 otherwise) or deleted (409: "cancel it instead"); the version is checked first, as for
  events.
- **`GET /series/{id}/passes`** lists every pass of the series, of every status, by name ignoring
  case, all at once: `{"passes": [...]}`. An unknown series is a 404, not an empty list.
- **Deleting a pass deletes its price options and covered events.** A series with passes can't be
  deleted (409, see "Series").

**A pass's prices** (M1 step 9b) are its own price options: who it is for and what it costs. A
pass doesn't use the events' ticket types, which belong to one event (Friday's "Adult" and
Saturday's "Adult" are two rows). `POST /passes/{id}/prices` adds one:

```json
{"name": "Adult", "description": "Over 18.", "amount": 130000, "visibility": "public"}
```

- **`name`** is required (at most 100 characters) and unique in the pass, ignoring case (409);
  **`description`** is optional (at most 2,000), e.g. who qualifies.
- **`amount`** is in minor units of the pass's currency, with the rules of a tier price: required
  (left out or `null` is a 400, never a free pass), from 0 to 99,999,999. It is set by the
  organizer, never computed from the events' prices, so a pass can be a deal.
- **`visibility`** is `public` (the default) or `admin`, like ticket types: a free invitation or a
  staff pass is `admin`, never shown to customers.
- **`GET /passes/{id}/prices`** lists the options in creation order, admin-only ones too, all at
  once: `{"prices": [...]}`. An option is changed and deleted at `/pass-prices/{id}`.
- **Options change while the pass is a draft** (409 once it is announced or cancelled). Each change
  locks the pass first and then the option, like a tier price with its event, so the pass can't be
  announced before the change commits; announcing will need at least one option (M1 step 11).

**The events a pass covers** (M1 step 9b) say, for each event, the tier its ticket comes from. A
3-day pass covers Friday, Saturday and Sunday, each with that day's "3-day pass" tier. The pass has
no tickets of its own: booking it (M3) takes one ticket from each of these tiers.
`POST /passes/{id}/events` adds one:

```json
{"event_id": "<Friday>", "tier_id": "<Friday's 3-day pass tier>"}
```

- **The event** must be in the pass's series and its currency (400 on `event_id`), and not
  cancelled (409). A pass covers each event once (409); to take its ticket from another tier,
  change the tier.
- **The tier** must be one of that event's (400 on `tier_id`), of the pass's kind (400), and sold
  through passes: `pass_only` (a quota only passes take) or `shared` (a pool with single tickets).
  A `single` tier is a 409: make it `pass_only` or `shared` first. Two passes may share a tier.
- **A `same_seat` pass** keeps one seat for all its events, so they must all be in one layout
  (409); a `per_event` pass and a standing pass may cover events anywhere.
- **`GET /passes/{id}/events`** lists them by the events' start time: `{"events": [...]}`. One row
  is `/passes/{id}/events/{event_id}`; `PATCH` changes only its `tier_id` (same rules), `DELETE`
  takes the event out of the pass.
- **They change while the pass is a draft** (409 after). Each change locks the pass, then the event
  (`FOR SHARE`), then the row: with the event locked, neither it nor its tiers can change until the
  commit, so the checks stay true. The database checks the same rules with migration 15's foreign
  keys.

**What passes block.** A pass holds its events, their tiers and its own currency in place, so it
never loses a day, sells a day in another currency, or splits a season seat across layouts:

| What | Refused while | 409 |
|---|---|---|
| Deleting an event, moving it to another series or out of its series, changing its currency | a pass covers it | "passes cover the event: take it out of them before deleting it or changing its series or currency" |
| Moving an event to another layout | a `same_seat` pass covers it (a `per_event` or standing pass doesn't hold the layout) | "a same_seat pass covers the event: its events stay in one layout, so take it out of the pass before moving it" |
| Deleting a tier | a pass takes tickets from it | "a pass takes tickets from the tier: give the pass another tier, or take the event out of it, first" |
| Changing a pass's currency | it has price options | "pass has prices: its currency can't change" |
| Changing a pass's currency | it covers events | "pass covers events: take them out before changing its currency" |

Most are refused by migration 15's foreign keys, recognised by name: Postgres checks with the rows
locked, so a pass gaining the event or tier at the same moment can't slip past. No key covers the
layout or the prices, so the service checks those with the event, or the pass, locked; a pass
gains an event only with the event locked, and an option only with the pass locked. Changing a
tier's `sold_via` to `single` is refused while a pass uses it (see "Ticket tiers").

**Events and the venue tree.** Once an event is in a layout, it limits what can happen to the
layout, its hall and its venue. "Upcoming" means submitted, confirmed or announced and not over
yet (the hall reservation's end when there is one, else the show's); drafts never count.

| What | Refused while | 409 |
|---|---|---|
| Deleting a venue, hall or layout | any event is in it, a draft too | "events are in it: archive it instead, or delete its draft events first" |
| Archiving a venue, hall or layout | an upcoming event is held in it (past and cancelled ones don't block it: archiving keeps history) | "it has upcoming events: they must take place or be cancelled first" |
| Deactivating a layout | any event of it has left the draft stage, past and cancelled ones too (the venue was asked for this setup, or agreed and it is frozen; a copy changes it, M1 step 11) | "layout has events past the draft stage: it can't go back to a draft" |
| Changing a venue's address, location or time zone | a confirmed event is in it (confirmed, announced or cancelled, past ones too); its name and description still change | "venue's address, location and time zone can't change: confirmed events are in it (a venue that moves is a new venue)" |

Each check runs with the row being changed locked (`FOR UPDATE`; archiving a venue now locks it
too), and the lifecycle's steps lock what their rules depend on with shared locks (submit and
announce the venue, hall and layout; confirm the venue), so a check and a step can't pass each
other.

Errors from the admin API are **RFC 9457 Problem Details** with `Content-Type:
application/problem+json`:

```json
{"type":"about:blank","title":"Not Found","status":404,"detail":"venue not found","instance":"/api/v1/admin/venues/abc"}
```

| Status | When | `detail` |
|---|---|---|
| `400` | invalid fields | "the request has invalid fields; see errors", plus an `errors` list with every problem at once: `[{"field":"address.city","message":"is required"}, ...]`. `field` is the path in the JSON, with array indexes in brackets (`rows[1].seats[0].type`), as in the decoding errors below. |
| `400` | a list query with a `status` other than `active` or `archived`, a `limit` that isn't a whole number from 1 to 100 (1 to 500 for an event's tickets), a `cursor` that isn't a `next_cursor`, or a `tier_id` or `section_id` that isn't a UUID | "the request has invalid fields; see errors", with `field` `status`, `limit`, `cursor`, `tier_id` or `section_id` |
| `400` | a body that can't be read: empty, not valid JSON, a value of the wrong type, an unknown field, more than one object | what is wrong, e.g. `unknown field "nmae"` or `location.latitude must be a number` |
| `400` | an `If-Match` that isn't one ETag as the API sends it | "the If-Match header must be one ETag exactly as this API sent it, e.g. \"3\"" |
| `400` | putting more than 50,000 seats in a tier, or taking them out, in one request | "the request names N seats: at most 50000 in one request" |
| `400` | creating or deleting more than 50,000 places of a standing tier in one request | "the request changes N places: at most 50000 in one request" |
| `404` | no venue has the id, or the id isn't a UUID (also for `/venues/{id}/halls`) | "venue not found" |
| `404` | no hall has the id, or the id isn't a UUID (also for `/halls/{id}/layouts`) | "hall not found" |
| `404` | no layout has the id, or the id isn't a UUID (also for `/layouts/{id}/sections`) | "layout not found" |
| `404` | no section has the id, or the id isn't a UUID (also for `/sections/{id}/seats`, and for `/tiers/{id}/places/{section_id}`, where a section of another layout is unknown too) | "section not found" |
| `404` | no seat has the id, or the id isn't a UUID | "seat not found" |
| `404` | deleting a row the section has no seat in | "row not found in this section" |
| `404` | no event has the id, or the id isn't a UUID (also for `/events/{id}/tiers`, `/events/{id}/ticket-types`, `/events/{id}/prices` and `/events/{id}/tickets`) | "event not found" |
| `404` | no series has the id, or the id isn't a UUID (also for `/series/{id}/events` and `/series/{id}/passes`) | "series not found" |
| `404` | no tier has the id, or the id isn't a UUID (also for `POST /tiers/{id}/prices`) | "tier not found" |
| `404` | no ticket type has the id, or the id isn't a UUID | "ticket type not found" |
| `404` | the ticket type has no price in the tier, or either id isn't a UUID | "price not found" |
| `404` | no pass has the id, or the id isn't a UUID (also for `/passes/{id}/prices` and `/passes/{id}/events`) | "pass not found" |
| `404` | the pass doesn't cover the event, or either id isn't a UUID | "the pass doesn't cover this event" |
| `404` | no price option of a pass has the id, or the id isn't a UUID | "pass price not found" |
| `409` | changing or archiving an archived venue, or creating, changing, archiving or restoring a hall in one, or any change to a layout of one of its halls; restoring an active venue | "venue is archived: restore it first" / "venue is not archived" |
| `409` | changing or archiving an archived hall, or creating or changing a layout in one; restoring an active one | "hall is archived: restore it first" / "hall is not archived" |
| `409` | creating, renaming or restoring a hall onto a name another active hall of the venue has (ignoring case) | "another hall of this venue already has this name" |
| `409` | changing, activating, deactivating or archiving an archived layout; restoring a draft or active one; activating an active one; deactivating a draft | "layout is archived: restore it first" / "layout is not archived" / "layout is already active" / "layout is not active" |
| `409` | activating a layout without sections | "layout has no sections: add one before activating it" |
| `409` | activating a layout with a seated section without seats | "layout has seated sections without seats: add seats to … before activating it", naming them |
| `409` | creating rows of seats in, listing the seats of, or deleting a row of, a standing section | "section is standing: it has a capacity, not seats" |
| `409` | creating seats, or changing a seat, onto a row and seat position another seat of the section has | "another seat of this section is already at this row and seat position" |
| `409` | creating seats, or changing a seat, onto a row and seat label another seat of the section has (ignoring case) | "another seat of this section already has this row and seat label" |
| `409` | creating an event in, or moving one to, a draft layout | "layout is not active" |
| `409` | changing an event that isn't a draft | "event is not a draft: once submitted it changes through its lifecycle" |
| `409` | a lifecycle step the event's status doesn't allow | "can't submit an event with status confirmed" (the step and the status) |
| `409` | submitting an event for a time another event of the hall holds | "another event holds the hall at this time: choose another time, or withdraw that event" |
| `409` | announcing an event that isn't ready | "event isn't ready to announce: no tickets: give its tiers seats or places" or "…: tiers without tickets: Empty; tiers without a price: VIP; pass_only tiers no pass uses: Quota; Floor holds 200 but has 300 tickets; the hall holds 250 but the event has 300 tickets" (only the problems it has) |
| `409` | submitting, confirming, announcing or rescheduling an event whose start has passed | "event has started: a date that has passed can't be submitted, confirmed, announced or rescheduled" |
| `409` | cancelling an event whose end has passed | "event has ended: it took place and can't be cancelled" |
| `409` | deleting an announced or cancelled event | "event is announced: cancel it instead" |
| `409` | deleting a series with events, or with passes | "series has events: only an empty series can be deleted" / "series has passes: only an empty series can be deleted" |
| `409` | creating or renaming a tier onto a name another tier of the event has (ignoring case) | "another tier of this event already has this name" |
| `409` | changing `sold_as` of a tier with tickets | "tier has tickets: sold_as can't change" |
| `409` | making a tier with prices `pass_only` | "tier has prices: delete them before selling it only through passes" |
| `409` | making a tier a pass uses `single` | "a pass uses the tier: it can't go back to single" |
| `409` | pricing a `pass_only` tier | "tier is sold only through passes: the pass's price applies, it has none of its own" |
| `409` | creating or renaming a pass onto a name another pass of the series has (ignoring case) | "another pass of this series already has this name" |
| `409` | changing a pass that isn't a draft | "pass is not a draft: once announced it changes through its lifecycle" |
| `409` | deleting an announced or cancelled pass | "pass is announced: cancel it instead" |
| `409` | creating or renaming a pass's price option onto a name another option of the pass has (ignoring case) | "another price of this pass already has this name" |
| `409` | creating, changing or deleting a price option or a covered event of an announced or cancelled pass | "pass has been announced: its prices and events can't change" |
| `409` | adding an event a pass already covers | "the pass already covers this event: change its tier instead" |
| `409` | adding an event to a pass, or changing its tier, with a `single` tier | "tier is sold only as single tickets: make it pass_only or shared first" |
| `409` | adding an event in another layout to a `same_seat` pass | "a same_seat pass keeps one seat for every event: its events must be in one layout" |
| `409` | adding a cancelled event to a pass, or changing its tier there | "event is cancelled: a pass can't cover it" |
| `409` | deleting an event a pass covers, moving it to another series or out of its series, or changing its currency | "passes cover the event: take it out of them before deleting it or changing its series or currency" |
| `409` | moving an event a `same_seat` pass covers to another layout | "a same_seat pass covers the event: its events stay in one layout, so take it out of the pass before moving it" |
| `409` | deleting a tier a pass takes tickets from | "a pass takes tickets from the tier: give the pass another tier, or take the event out of it, first" |
| `409` | changing the currency of a pass with price options, or with events | "pass has prices: its currency can't change" / "pass covers events: take them out before changing its currency" |
| `409` | creating or renaming a ticket type onto a name another type of the event has (ignoring case) | "another ticket type of this event already has this name" |
| `409` | pricing a ticket type in a tier that already has a price for it | "this ticket type already has a price in this tier: change it instead" |
| `409` | changing the currency of an event with prices | "event has prices: its currency can't change" |
| `409` | putting seats in, or taking them out of, a standing tier | "tier is standing: it is given places, not seats" |
| `409` | setting or listing places of a seated tier | "tier is seated: it is given seats, not places" |
| `409` | setting places of a tier in a seated section | "section is seated: it has seats, not places" |
| `409` | setting places over the section's capacity, counting the event's other tiers | "Floor holds 500: other tiers have 300 places in it, so this tier can have at most 200" |
| `409` | putting seats in a tier when some are in another tier of the event, without `"move": true` | "N seats are in other tiers: Block 101 A-1 (Stalls), …: send "move": true to move them to this tier", naming up to 10 |
| `409` | deleting a section, a seat or a row of seats that has tickets of an event | "section has tickets: take its seats or places out of the events' tiers first" / "seats with tickets can't be deleted: take them out of the events' tiers first" |
| `409` | moving a draft event with tickets to another layout | "event has tickets: take them out of its tiers before moving it to another layout" |
| `409` | putting seats or places in a tier so that a section sold whole would have tickets in another tier too | "a section sold whole can't be shared with another tier: Block 101 (Boxes, VIP), …", naming up to 10 |
| `409` | putting seats in a tier when the event's layout isn't active (or its hall or venue is archived) | "layout is not active" / "layout is archived: restore it first" / … |
| `409` | creating, changing or deleting a tier, ticket type, price or ticket of an announced or cancelled event | "event has been announced: its tiers, ticket types, prices and tickets can't change" |
| `409` | deleting a venue, hall or layout any event is in | "events are in it: archive it instead, or delete its draft events first" |
| `409` | archiving a venue, hall or layout while an upcoming event is held in it | "it has upcoming events: they must take place or be cancelled first" |
| `409` | deactivating a layout with an event past the draft stage | "layout has events past the draft stage: it can't go back to a draft" |
| `409` | changing a venue's address, location or time zone once a confirmed event is in it | "venue's address, location and time zone can't change: confirmed events are in it (a venue that moves is a new venue)" |
| `409` | creating, renaming or restoring a layout onto a name another layout of the hall has (ignoring case; archived layouts don't count) | "another layout of this hall already has this name" |
| `409` | creating, changing or deleting a section, or seats, of an active layout | "layout is active: deactivate it first" |
| `409` | creating or renaming a section onto a name another section of the layout has (ignoring case) | "another section of this layout already has this name" |
| `412` | `If-Match` names a version that isn't the current one | "it has changed since you read it: GET it again, then repeat your request with its new ETag in If-Match" |
| `413` | body over 64 KiB (512 KiB for `POST /sections/{id}/seats`) | "the request body must be at most 65536 bytes" (or 524288) |
| `415` | `Content-Type` isn't `application/json` (for PATCH also `application/merge-patch+json`) | what to send instead |
| `428` | a change without `If-Match`, or with `If-Match: *` | how to send it |
| `500` | anything unexpected, e.g. the database fails | none; the cause is logged as `request failed` at ERROR, with the request ID |

The checks run in this order: the id (404), then `If-Match` (428 / 400), then the body (415, 413,
400), then the service (404, 412, 409, 400; for a hall, a layout or a section, an archived
parent's 409, for a section an active layout's, for a tier, ticket type or price an announced event's, and for a pass's price option or covered event an announced pass's, comes before the 412). A missing `location.latitude` or
`location.longitude` is checked in the handler, before the service, so it is reported on its
own, before the other field problems. The `/healthz` and `/readyz` bodies, Gin's
`404 page not found` for unknown routes and the recovery middleware's 500 don't use this format yet.

## Logging

- `log/slog` writing to **stdout**; the platform (Docker, Kubernetes) collects it. The app never
  writes log files.
- `LOG_FORMAT=json` (default) writes one JSON object per line; `text` writes `key=value` lines for
  reading in a terminal. `LOG_LEVEL` sets the minimum level written.
- One logger is created in `run` and passed through constructors; there is no global logger.
- **Request IDs:** a wrapping slog handler (`telemetry`) adds `request_id` to every line logged
  with a context that carries one, like MDC in SLF4J. This only works with the `...Context` log
  methods (`logger.InfoContext(ctx, ...)`, `logger.Log(ctx, ...)`); lines logged without the
  request's context, such as the startup lines, have no `request_id`.

Example output:

```json
{"time":"…","level":"INFO","msg":"starting ticketing","http_addr":":8080","log_level":"info","log_format":"json"}
{"time":"…","level":"INFO","msg":"connected to postgres","host":"localhost","database":"ticketing"}
{"time":"…","level":"INFO","msg":"http server listening","addr":"[::]:8080"}
{"time":"…","level":"WARN","msg":"http request","method":"GET","path":"/nope","status":404,"duration_ms":0,"client_ip":"::1","request_id":"e9ad819b-a0d8-4eb2-9808-5c1c2432f07d"}
```
