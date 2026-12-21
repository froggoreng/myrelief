BEGIN;

ALTER TABLE claims DROP CONSTRAINT IF EXISTS claims_status_valid;
ALTER TABLE claims
    ADD CONSTRAINT claims_status_valid
    CHECK (status IN ('CLAIMED', 'DELIVERED', 'EXPIRED', 'CANCELLED'));

ALTER TABLE ledger_events DROP CONSTRAINT IF EXISTS ledger_event_type_valid;
ALTER TABLE ledger_events
    ADD CONSTRAINT ledger_event_type_valid
    CHECK (event_type IN ('NEED_OPENED', 'CLAIMED', 'DELIVERED', 'EXPIRED', 'CANCELLED'));

COMMIT;
