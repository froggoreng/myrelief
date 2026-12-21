BEGIN;

ALTER TABLE pps_centers
    ADD COLUMN IF NOT EXISTS lat DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS lng DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS incident_type TEXT NOT NULL DEFAULT 'flood';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'pps_centers_incident_type_valid'
    ) THEN
        ALTER TABLE pps_centers
            ADD CONSTRAINT pps_centers_incident_type_valid
            CHECK (incident_type IN ('flood', 'water_cut', 'food_drive'));
    END IF;
END $$;

-- Backfill real Shah Alam coordinates for existing seeded PPS centres.
UPDATE pps_centers SET lat = 3.0738, lng = 101.4910, incident_type = 'flood'
WHERE name = 'PPS Seksyen 7' AND lat IS NULL;

UPDATE pps_centers SET lat = 3.1561, lng = 101.5313, incident_type = 'flood'
WHERE name = 'PPS Kampung Melayu Subang' AND lat IS NULL;

UPDATE pps_centers SET lat = 3.0956, lng = 101.4480, incident_type = 'flood'
WHERE name = 'PPS Bukit Raja' AND lat IS NULL;

-- Seed two additional community relief centres to showcase multi-incident filtering.
INSERT INTO pps_centers (name, area, lat, lng, incident_type) VALUES
    ('Seksyen 13 Water Hub', 'Shah Alam', 3.0769, 101.5476, 'water_cut'),
    ('Surau Setia Alam Food Bank', 'Setia Alam', 3.1003, 101.4597, 'food_drive')
ON CONFLICT (name) DO NOTHING;

WITH new_needs AS (
    INSERT INTO supply_needs (center_id, item_name, quantity_needed)
    SELECT c.id, v.item, v.qty
    FROM (VALUES
        ('Seksyen 13 Water Hub',       'Drinking water packs (24x500ml)', 180),
        ('Seksyen 13 Water Hub',       'Water jerry cans (20L)',           60),
        ('Surau Setia Alam Food Bank', 'Rice packs (5kg)',                100),
        ('Surau Setia Alam Food Bank', 'Canned sardines (packs)',          80)
    ) AS v(center_name, item, qty)
    JOIN pps_centers c ON c.name = v.center_name
    ON CONFLICT (center_id, item_name) DO NOTHING
    RETURNING id, quantity_needed
)
INSERT INTO ledger_events (need_id, event_type, quantity, actor, metadata)
SELECT id, 'NEED_OPENED', quantity_needed, 'seed', '{}'::jsonb FROM new_needs;

COMMIT;
