-- name: CreateTierPrice :one
-- CreateTierPrice inserts the price of one ticket type in one tier and returns it. Postgres fills
-- in version (1), created_at and updated_at. event_id must be the tier's event: the two foreign
-- keys compare it with the tier's (tier_prices_tier_id_fkey) and the ticket type's
-- (tier_prices_ticket_type_id_fkey), so a type of another event, or none, breaks the second. A
-- price the pair already has breaks tier_prices_pkey. The caller recognizes each by name. Run it
-- after GetEventForUpdate in the same transaction, which checks the event isn't announced.
INSERT INTO tier_prices (tier_id, ticket_type_id, event_id, price_amount)
VALUES (@tier_id, @ticket_type_id, @event_id, @price_amount)
RETURNING *;

-- name: GetTierPrice :one
-- GetTierPrice returns pgx.ErrNoRows if the ticket type has no price in the tier.
SELECT * FROM tier_prices
WHERE tier_id = @tier_id AND ticket_type_id = @ticket_type_id;

-- name: GetTierPriceForUpdate :one
-- GetTierPriceForUpdate is GetTierPrice that also locks the row until the transaction ends, like
-- GetTierForUpdate. Use it in postgres.WithTx, after GetEventForUpdate (the parent before the
-- child).
SELECT * FROM tier_prices
WHERE tier_id = @tier_id AND ticket_type_id = @ticket_type_id
FOR UPDATE;

-- name: ListEventTierPrices :many
-- ListEventTierPrices returns every price of an event, row by row of the price matrix: by tier and
-- then by ticket type, each in the order they were created. It is empty when there are none (or
-- the event id is unknown: check the event to tell them apart). It starts from the event's tiers
-- (ticket_tiers_event_id_name_key) and finds their prices by the primary key, whose first column
-- is tier_id, so tier_prices needs no index on event_id.
SELECT p.tier_id, p.ticket_type_id, p.event_id, p.price_amount, p.version, p.created_at, p.updated_at
FROM ticket_tiers t
JOIN tier_prices p ON p.tier_id = t.id
JOIN ticket_types tt ON tt.id = p.ticket_type_id
WHERE t.event_id = @event_id
ORDER BY t.created_at, t.id, tt.created_at, tt.id;

-- name: UpdateTierPrice :one
-- UpdateTierPrice sets the amount of a price and adds 1 to its version, if the price still has the
-- version the change was based on (compare and set). pgx.ErrNoRows means no row matched: no such
-- price, or its version is different. Run it after GetTierPriceForUpdate in the same
-- transaction, which tells those cases apart.
UPDATE tier_prices SET
    price_amount = @price_amount,
    version = version + 1,
    updated_at = now()
WHERE tier_id = @tier_id AND ticket_type_id = @ticket_type_id AND version = @version
RETURNING *;

-- name: DeleteTierPrice :execrows
-- DeleteTierPrice deletes the price if it still has the expected version and returns the number
-- of deleted rows: 0 means no such price, or its version is different. The ticket type is then
-- no longer sold in the tier.
DELETE FROM tier_prices
WHERE tier_id = @tier_id AND ticket_type_id = @ticket_type_id AND version = @version;

-- name: EventHasTierPrices :one
-- EventHasTierPrices reports whether any tier of the event has a price. An event with prices keeps
-- its currency, since the amounts are in it. Lock the event (FOR UPDATE) first, so that no price
-- can be created between this check and the change it is for. It finds them as
-- ListEventTierPrices does.
SELECT EXISTS (
    SELECT 1 FROM ticket_tiers t
    JOIN tier_prices p ON p.tier_id = t.id
    WHERE t.event_id = @event_id
);
