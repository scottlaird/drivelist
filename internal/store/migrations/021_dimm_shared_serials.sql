-- Migration 020 keyed every module with a usable-looking serial by part
-- and serial. Soldered memory can give every package the same serial
-- (LPDDR5 reporting 20000000 in all eight channels), and those became
-- one module present in many slots at once, sharing one size. Ingest now
-- keys a part and serial that one report shows in more than one slot by
-- slot, as for placeholder serials; this splits the modules already
-- merged: every placement of a module that is in more than one slot of
-- one host now gets a module of its own, keyed by its host and slot. (A
-- module open on two hosts is more likely one that moved before the host
-- it left has reported, and is left alone.)
CREATE TEMP TABLE dimm_shared AS
SELECT DISTINCT module_id FROM (
  SELECT module_id FROM dimm_placement WHERE ended_at IS NULL GROUP BY module_id, host_id HAVING COUNT(*) > 1);

INSERT INTO dimm_module (key, manufacturer, part, serial, size_bytes, ranks, type, total_width, data_width, status, first_seen, last_seen)
SELECT 'slot:' || p.host_id || ':' || p.key || '|' || m.part, MAX(m.manufacturer), MAX(m.part), MAX(m.serial), MAX(m.size_bytes), MAX(m.ranks), MAX(m.type),
       MAX(m.total_width), MAX(m.data_width), MAX(m.status), MIN(p.first_seen), MAX(p.last_seen)
FROM dimm_placement p JOIN dimm_module m ON m.module_id = p.module_id
WHERE p.module_id IN (SELECT module_id FROM dimm_shared)
GROUP BY p.host_id, p.key, m.part
ON CONFLICT (key) DO UPDATE SET first_seen = MIN(first_seen, excluded.first_seen), last_seen = MAX(last_seen, excluded.last_seen);

UPDATE dimm_placement
SET module_id = (SELECT x.module_id FROM dimm_module x
                 WHERE x.key = 'slot:' || dimm_placement.host_id || ':' || dimm_placement.key || '|' ||
                               (SELECT m.part FROM dimm_module m WHERE m.module_id = dimm_placement.module_id))
WHERE module_id IN (SELECT module_id FROM dimm_shared);

DELETE FROM dimm_module WHERE module_id IN (SELECT module_id FROM dimm_shared);
DROP TABLE dimm_shared;
