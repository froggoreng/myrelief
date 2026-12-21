BEGIN;

-- Ensure CANCELLED status is supported even on fresh 001 + 002 setups.
ALTER TABLE claims DROP CONSTRAINT IF EXISTS claims_status_valid;
ALTER TABLE claims
    ADD CONSTRAINT claims_status_valid
    CHECK (status IN ('CLAIMED', 'DELIVERED', 'EXPIRED', 'CANCELLED'));

ALTER TABLE ledger_events DROP CONSTRAINT IF EXISTS ledger_event_type_valid;
ALTER TABLE ledger_events
    ADD CONSTRAINT ledger_event_type_valid
    CHECK (event_type IN ('NEED_OPENED', 'CLAIMED', 'DELIVERED', 'EXPIRED', 'CANCELLED'));

-- 1. Multi-District Shelters (pps_centers)
ALTER TABLE pps_centers
    ADD COLUMN IF NOT EXISTS district TEXT NOT NULL DEFAULT 'Shah Alam',
    ADD COLUMN IF NOT EXISTS latitude DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS longitude DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS evacuee_count INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS bed_capacity INT NOT NULL DEFAULT 500,
    ADD COLUMN IF NOT EXISTS is_open BOOLEAN NOT NULL DEFAULT TRUE;

UPDATE pps_centers
SET name = 'Dewan MBSA Seksyen 7',
    area = 'Seksyen 7',
    district = 'Shah Alam',
    latitude = 3.0704,
    longitude = 101.4805,
    evacuee_count = 420,
    bed_capacity = 600,
    is_open = TRUE
WHERE name IN ('PPS Seksyen 7', 'Dewan MBSA Seksyen 7');

UPDATE pps_centers
SET name = 'Dewan Kampung Melayu Subang',
    area = 'Kampung Melayu Subang',
    district = 'Shah Alam',
    latitude = 3.1623,
    longitude = 101.5363,
    evacuee_count = 310,
    bed_capacity = 500,
    is_open = TRUE
WHERE name IN ('PPS Kampung Melayu Subang', 'Dewan Kampung Melayu Subang');

UPDATE pps_centers
SET name = 'Dewan Bukit Raja',
    area = 'Bukit Raja',
    district = 'Klang',
    latitude = 3.0900,
    longitude = 101.4700,
    evacuee_count = 190,
    bed_capacity = 400,
    is_open = TRUE
WHERE name IN ('PPS Bukit Raja', 'Dewan Bukit Raja');

-- Keep any earlier community hubs populated with valid coordinates if present.
UPDATE pps_centers
SET district = 'Shah Alam', latitude = 3.0769, longitude = 101.5476, evacuee_count = 85, bed_capacity = 200
WHERE name = 'Seksyen 13 Water Hub' AND latitude IS NULL;

UPDATE pps_centers
SET district = 'Shah Alam', latitude = 3.1003, longitude = 101.4597, evacuee_count = 60, bed_capacity = 180
WHERE name = 'Surau Setia Alam Food Bank' AND latitude IS NULL;

INSERT INTO pps_centers (name, area, district, latitude, longitude, evacuee_count, bed_capacity, is_open)
VALUES
    ('Dewan Taman Sri Muda', 'Taman Sri Muda', 'Klang', 3.0280, 101.5390, 380, 450, TRUE),
    ('Dewan Sungai Lui', 'Sungai Lui', 'Hulu Langat', 3.1730, 101.8740, 120, 300, TRUE)
ON CONFLICT (name) DO UPDATE
SET district = EXCLUDED.district,
    latitude = EXCLUDED.latitude,
    longitude = EXCLUDED.longitude,
    evacuee_count = EXCLUDED.evacuee_count,
    bed_capacity = EXCLUDED.bed_capacity,
    is_open = EXCLUDED.is_open;

-- 2. Categorized Help Requests (supply_needs)
ALTER TABLE supply_needs
    ADD COLUMN IF NOT EXISTS category TEXT NOT NULL DEFAULT 'ITEMS',
    ADD COLUMN IF NOT EXISTS unit_label TEXT NOT NULL DEFAULT 'units';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'supply_needs_category_valid'
    ) THEN
        ALTER TABLE supply_needs
            ADD CONSTRAINT supply_needs_category_valid
            CHECK (category IN ('ITEMS', 'GEAR', 'VOLUNTEER'));
    END IF;
END $$;

UPDATE supply_needs SET unit_label = 'tins' WHERE item_name ILIKE '%milk%';
UPDATE supply_needs SET unit_label = 'packs' WHERE item_name ILIKE '%packs%';
UPDATE supply_needs SET unit_label = 'blankets' WHERE item_name ILIKE '%blanket%';
UPDATE supply_needs SET unit_label = 'cans' WHERE item_name ILIKE '%jerry%';

WITH new_needs AS (
    INSERT INTO supply_needs (center_id, item_name, quantity_needed, category, unit_label)
    SELECT c.id, v.item, v.qty, v.cat, v.unit
    FROM (VALUES
        -- ITEMS for new hotspot shelters
        ('Dewan Taman Sri Muda',        'Ready-to-eat hot meals',          200, 'ITEMS',     'meals'),
        ('Dewan Taman Sri Muda',        'Baby & adult diapers',             90, 'ITEMS',     'packs'),
        ('Dewan Sungai Lui',            'Drinking water packs (24x500ml)', 120, 'ITEMS',     'packs'),
        ('Dewan Sungai Lui',            'Clean sleeping mats & pillows',    60, 'ITEMS',     'sets'),
        -- GEAR across shelters
        ('Dewan Taman Sri Muda',        'Water Jet (Mud Cleanup)',           6, 'GEAR',      'units'),
        ('Dewan MBSA Seksyen 7',        'Portable Generator',                3, 'GEAR',      'units'),
        ('Dewan Sungai Lui',            '4x4 Pickup Truck',                  4, 'GEAR',      'vehicles'),
        ('Dewan Bukit Raja',            'Heavy-duty Extension Reels',        8, 'GEAR',      'reels'),
        -- VOLUNTEER shifts across shelters
        ('Dewan Taman Sri Muda',        'Mud Cleanup Crew (9 AM)',          15, 'VOLUNTEER', 'people'),
        ('Dewan MBSA Seksyen 7',        'First Aid Helper',                  4, 'VOLUNTEER', 'people'),
        ('Dewan Kampung Melayu Subang', 'Warm Meal Packing Team',           10, 'VOLUNTEER', 'people'),
        ('Dewan Sungai Lui',            'Elderly Check-In & Transport',      6, 'VOLUNTEER', 'people')
    ) AS v(center_name, item, qty, cat, unit)
    JOIN pps_centers c ON c.name = v.center_name
    ON CONFLICT (center_id, item_name) DO UPDATE
        SET category = EXCLUDED.category,
            unit_label = EXCLUDED.unit_label
    RETURNING id, quantity_needed, (xmax = 0) AS inserted
)
INSERT INTO ledger_events (need_id, event_type, quantity, actor, metadata)
SELECT id, 'NEED_OPENED', quantity_needed, 'seed', '{}'::jsonb
FROM new_needs
WHERE inserted;

-- 3. Waze-Style Community Alerts (community_alerts)
CREATE TABLE IF NOT EXISTS community_alerts (
    id            SERIAL PRIMARY KEY,
    district      TEXT             NOT NULL,
    alert_type    TEXT             NOT NULL CHECK (alert_type IN ('FLOOD', 'LANDSLIDE', 'WATER_CUT', 'FIRE', 'FALLEN_TREE')),
    title         TEXT             NOT NULL,
    description   TEXT             NOT NULL DEFAULT '',
    severity      TEXT             NOT NULL DEFAULT 'WATCH' CHECK (severity IN ('WATCH', 'DANGER')),
    reported_by   TEXT             NOT NULL DEFAULT 'Community member',
    latitude      DOUBLE PRECISION NOT NULL,
    longitude     DOUBLE PRECISION NOT NULL,
    confirmations INT              NOT NULL DEFAULT 1 CHECK (confirmations >= 1),
    status        TEXT             NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'CLEARED')),
    expires_at    TIMESTAMPTZ      NOT NULL DEFAULT (NOW() + INTERVAL '3 hours'),
    created_at    TIMESTAMPTZ      NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_community_alerts_status_expires ON community_alerts(status, expires_at);

INSERT INTO community_alerts (district, alert_type, title, description, severity, reported_by, latitude, longitude, confirmations, status, expires_at)
SELECT v.district, v.alert_type, v.title, v.description, v.severity, v.reported_by, v.lat, v.lng, v.conf, 'ACTIVE', NOW() + INTERVAL '6 hours'
FROM (VALUES
    ('Shah Alam',   'FLOOD',       'Flooded Road: Jalan Sungai Rasau',        'Ankle-to-knee water near the toll underpass. Small cars please use Federal Highway.', 'DANGER', 'Hafiz (Motorist)', 3.0585, 101.4932, 7),
    ('Shah Alam',   'WATER_CUT',   'Water Cut: Seksyen 7 & Padang Jawa',      'Low pressure since 6 AM. Free water tanker parked at Masjid Sultan Salahuddin.',     'WATCH',  'Kak Nora',         3.0662, 101.4881, 4),
    ('Hulu Langat', 'LANDSLIDE',   'Landslide Warning: Jalan Sungai Lui',     'Soil slip blocking half the left lane after Kampung Batu 18. Drive slowly.',          'DANGER', 'Abang Din (4x4)',  3.1682, 101.8645, 5),
    ('Klang',       'FALLEN_TREE', 'Fallen Tree: Persiaran Bukit Raja',       'Large branch across left lane heading toward Setia Alam. MBK crew notified.',         'WATCH',  'Daniel Lim',       3.0844, 101.4635, 3)
) AS v(district, alert_type, title, description, severity, reported_by, lat, lng, conf)
WHERE NOT EXISTS (
    SELECT 1 FROM community_alerts ca WHERE ca.title = v.title
);

-- 4. Out-of-the-Box Prevention (safe_zones & area_risk)
CREATE TABLE IF NOT EXISTS safe_zones (
    id        SERIAL PRIMARY KEY,
    district  TEXT             NOT NULL,
    name      TEXT             NOT NULL UNIQUE,
    zone_type TEXT             NOT NULL CHECK (zone_type IN ('HIGH_GROUND_PARKING', 'FREE_WATER_TANKER', 'CHARGING_HUB')),
    address   TEXT             NOT NULL,
    latitude  DOUBLE PRECISION NOT NULL,
    longitude DOUBLE PRECISION NOT NULL,
    notes     TEXT             NOT NULL DEFAULT ''
);

INSERT INTO safe_zones (district, name, zone_type, address, latitude, longitude, notes)
VALUES
    ('Shah Alam',   'AEON Shah Alam Rooftop Parking',        'HIGH_GROUND_PARKING', 'Seksyen 13, Shah Alam',                    3.0735, 101.5368, 'Levels 3A–Rooftop open overnight during heavy rain warnings.'),
    ('Shah Alam',   'Hospital Shah Alam Elevated Lot',       'HIGH_GROUND_PARKING', 'Persiaran Kayangan, Seksyen 7, Shah Alam', 3.0695, 101.4892, 'Multi-storey visitor deck — keep ambulance lanes clear.'),
    ('Shah Alam',   'Masjid Sultan Salahuddin Water Tanker', 'FREE_WATER_TANKER',   'Persiaran Masjid, Seksyen 14, Shah Alam',  3.0787, 101.5210, 'Bring clean bottles or jerry cans. Available 8 AM – 11 PM.'),
    ('Klang',       'Dewan Klang Solar Charging Hub',        'CHARGING_HUB',        'Jalan Meru, Klang',                        3.0485, 101.4486, '20 fast-charge outlets for phones, medical devices & power banks.'),
    ('Gombak',      'Melawati Mall Multi-Storey Safe Deck',  'HIGH_GROUND_PARKING', 'Taman Melawati, Gombak',                   3.2108, 101.7485, 'Upper levels sheltered above river overflow line.')
ON CONFLICT (name) DO UPDATE
SET district = EXCLUDED.district,
    zone_type = EXCLUDED.zone_type,
    address = EXCLUDED.address,
    latitude = EXCLUDED.latitude,
    longitude = EXCLUDED.longitude,
    notes = EXCLUDED.notes;

CREATE TABLE IF NOT EXISTS area_risk (
    id         SERIAL PRIMARY KEY,
    district   TEXT        NOT NULL UNIQUE,
    area_name  TEXT        NOT NULL,
    risk_level TEXT        NOT NULL CHECK (risk_level IN ('CALM', 'HEADS_UP', 'ACT_NOW')),
    headline   TEXT        NOT NULL,
    advice     TEXT        NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO area_risk (district, area_name, risk_level, headline, advice)
VALUES
    ('Shah Alam',   'Shah Alam & Padang Jawa',    'HEADS_UP', 'Heavy rain upstream along Sungai Damansara', 'Move cars from ground-level bays to high-ground parking before 8 PM and charge your power banks.'),
    ('Klang',       'Klang & Taman Sri Muda',     'ACT_NOW',  'Rising water reported near low-lying drains', 'Pack your family go-bag (IC, medicine, baby supplies) and avoid underpasses near Sungai Rasau.'),
    ('Hulu Langat', 'Hulu Langat & Sungai Lui',   'HEADS_UP', 'Continuous hillside rain since afternoon',    'Watch out for slope runoff along Jalan Sungai Lui and check in on elderly neighbours.'),
    ('Gombak',      'Gombak & Taman Melawati',    'CALM',     'Light passing showers — rivers flowing well', 'Good time to top up drinking water at home and keep a torchlight handy just in case.')
ON CONFLICT (district) DO UPDATE
SET area_name = EXCLUDED.area_name,
    risk_level = EXCLUDED.risk_level,
    headline = EXCLUDED.headline,
    advice = EXCLUDED.advice,
    updated_at = NOW();

COMMIT;
