BEGIN;

CREATE TABLE pps_centers (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       TEXT        NOT NULL UNIQUE,
    area       TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- quantity_claimed = units currently held by active claims (not yet delivered).
-- remaining need = quantity_needed - quantity_claimed - quantity_delivered.
CREATE TABLE supply_needs (
    id                 BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    center_id          BIGINT      NOT NULL REFERENCES pps_centers(id),
    item_name          TEXT        NOT NULL,
    quantity_needed    INTEGER     NOT NULL,
    quantity_claimed   INTEGER     NOT NULL DEFAULT 0,
    quantity_delivered INTEGER     NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT supply_needs_needed_positive CHECK (quantity_needed > 0),
    CONSTRAINT supply_needs_claimed_nonneg  CHECK (quantity_claimed >= 0),
    CONSTRAINT supply_needs_delivered_nonneg CHECK (quantity_delivered >= 0),
    CONSTRAINT supply_needs_not_oversubscribed
        CHECK (quantity_claimed + quantity_delivered <= quantity_needed),
    CONSTRAINT supply_needs_unique_item UNIQUE (center_id, item_name)
);
CREATE INDEX idx_supply_needs_center ON supply_needs(center_id);

CREATE TABLE claims (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    need_id        BIGINT      NOT NULL REFERENCES supply_needs(id),
    volunteer_name TEXT        NOT NULL,
    quantity       INTEGER     NOT NULL,
    status         TEXT        NOT NULL DEFAULT 'CLAIMED',
    expires_at     TIMESTAMPTZ NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT claims_quantity_positive CHECK (quantity > 0),
    CONSTRAINT claims_status_valid CHECK (status IN ('CLAIMED', 'DELIVERED', 'EXPIRED')),
    CONSTRAINT claims_volunteer_nonblank CHECK (length(btrim(volunteer_name)) > 0)
);
CREATE INDEX idx_claims_status_expires_at ON claims(status, expires_at);
CREATE INDEX idx_claims_need_id ON claims(need_id);

-- Append-only audit log. Every state change inserts a row; never updated/deleted.
CREATE TABLE ledger_events (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    need_id     BIGINT      NOT NULL REFERENCES supply_needs(id),
    claim_id    BIGINT      REFERENCES claims(id),
    event_type  TEXT        NOT NULL,
    quantity    INTEGER     NOT NULL,
    actor       TEXT,
    metadata    JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ledger_event_type_valid
        CHECK (event_type IN ('NEED_OPENED', 'CLAIMED', 'DELIVERED', 'EXPIRED')),
    CONSTRAINT ledger_quantity_nonneg CHECK (quantity >= 0)
);
CREATE INDEX idx_ledger_need_id ON ledger_events(need_id, id);
CREATE INDEX idx_ledger_claim_id ON ledger_events(claim_id);

CREATE FUNCTION ledger_events_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'ledger_events is append-only';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_ledger_events_no_update_delete
    BEFORE UPDATE OR DELETE ON ledger_events
    FOR EACH ROW EXECUTE FUNCTION ledger_events_immutable();

CREATE TRIGGER trg_ledger_events_no_truncate
    BEFORE TRUNCATE ON ledger_events
    FOR EACH STATEMENT EXECUTE FUNCTION ledger_events_immutable();

CREATE TABLE idempotency_keys (
    key             TEXT        PRIMARY KEY,
    request_hash    TEXT        NOT NULL,
    response_status INTEGER     NOT NULL,
    response_body   JSONB       NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT idempotency_key_nonblank CHECK (length(btrim(key)) > 0)
);

COMMIT;
