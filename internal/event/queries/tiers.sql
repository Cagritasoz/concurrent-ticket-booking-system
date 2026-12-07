-- name: CreateTier :one
-- CreateTier inserts a ticket tier of an event and returns it. Postgres fills in id, version (1),
-- created_at and updated_at. A name another tier of the event uses (ignoring case) breaks
-- ticket_tiers_event_id_name_key, and an unknown event ticket_tiers_event_id_fkey; the caller
-- recognizes each by name. A tier sold as whole sections and through passes breaks
-- ticket_tiers_section_sold_alone (the service checks it first). Run it after
-- GetEventForUpdate in the same transaction, which checks the event isn't announced and keeps it
-- so until the commit.
INSERT INTO ticket_tiers (event_id, name, description, kind, per_customer_limit, sold_as, sold_via)
VALUES (@event_id, @name, @description, @kind, @per_customer_limit, @sold_as, @sold_via)
RETURNING *;

-- name: GetTier :one
-- GetTier returns pgx.ErrNoRows if no tier has this id.
SELECT * FROM ticket_tiers
WHERE id = @id;

-- name: GetTierForUpdate :one
-- GetTierForUpdate is GetTier that also locks the row until the transaction ends, like
-- GetVenueForUpdate. Use it in postgres.WithTx, after GetEventForUpdate (the parent before the
-- child).
SELECT * FROM ticket_tiers
WHERE id = @id
FOR UPDATE;

-- name: ListTiers :many
-- ListTiers returns the tiers of an event in the order they were created, and an empty slice when
-- there are none (or the event id is unknown: check the event to tell them apart). There is no
-- paging, since an event has only a few tiers. ticket_tiers_event_id_name_key finds them; sorting
-- a few rows needs no index.
SELECT * FROM ticket_tiers
WHERE event_id = @event_id
ORDER BY created_at, id;

-- name: UpdateTier :one
-- UpdateTier replaces every changeable column of a tier and adds 1 to its version, if the tier
-- still has the version the change was based on (compare and set). Its event and kind never
-- change. sold_as may only change while the tier has no tickets: check TierHasTickets first.
-- sold_via may become pass_only only while the tier has no prices: check TierHasPrices first.
-- sold_via set to single while a pass uses the tier breaks pass_events_tier_sold_via_check: the
-- new value cascades to the pass's pass_events row (ON UPDATE CASCADE), whose CHECK refuses it.
-- pgx.ErrNoRows means no row matched: no tier has this id, or its version is different. Run it
-- after GetTierForUpdate in the same transaction, which tells those cases apart. A name another
-- tier of the event uses breaks ticket_tiers_event_id_name_key.
UPDATE ticket_tiers SET
    name = @name,
    description = @description,
    per_customer_limit = @per_customer_limit,
    sold_as = @sold_as,
    sold_via = @sold_via,
    version = version + 1,
    updated_at = now()
WHERE id = @id AND version = @version
RETURNING *;

-- name: TierHasTickets :one
-- TierHasTickets reports whether the tier has any ticket. Its event must be locked (FOR UPDATE),
-- so that tickets can't be created between this check and the change it is for.
-- tickets_tier_id_status_idx finds them.
SELECT EXISTS (
    SELECT 1 FROM tickets WHERE tier_id = @tier_id
);

-- name: DeleteTier :execrows
-- DeleteTier deletes the tier if it still has the expected version and returns the number of
-- deleted rows: 0 means no tier has this id or its version is different. Its prices go with it
-- (ON DELETE CASCADE); its tickets refuse (tickets_tier_id_fkey, no ON DELETE), so they are
-- deleted first.
DELETE FROM ticket_tiers
WHERE id = @id AND version = @version;

-- name: TierHasPrices :one
-- TierHasPrices reports whether the tier has any price. A tier sold only through passes has none,
-- since the pass's price applies. Its event must be locked (FOR UPDATE), so that no price can be
-- created between this check and the change it is for. tier_prices_pkey finds them.
SELECT EXISTS (
    SELECT 1 FROM tier_prices WHERE tier_id = @tier_id
);
