BEGIN;

INSERT INTO pps_centers (name, area) VALUES
    ('PPS Seksyen 7', 'Shah Alam'),
    ('PPS Kampung Melayu Subang', 'Shah Alam'),
    ('PPS Bukit Raja', 'Klang / Shah Alam');

INSERT INTO supply_needs (center_id, item_name, quantity_needed)
SELECT c.id, v.item, v.qty
FROM (VALUES
    ('PPS Seksyen 7',             'Baby milk formula (tins)',        60),
    ('PPS Seksyen 7',             'Drinking water packs (24x500ml)', 200),
    ('PPS Kampung Melayu Subang', 'Dry blankets',                    150),
    ('PPS Kampung Melayu Subang', 'Drinking water packs (24x500ml)', 250),
    ('PPS Bukit Raja',            'Power banks',                     40),
    ('PPS Bukit Raja',            'Dry blankets',                    100)
) AS v(center_name, item, qty)
JOIN pps_centers c ON c.name = v.center_name;

INSERT INTO ledger_events (need_id, event_type, quantity, actor, metadata)
SELECT id, 'NEED_OPENED', quantity_needed, 'seed', '{}'::jsonb FROM supply_needs;

COMMIT;
