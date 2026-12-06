-- Memory modules tracked like drives and optics: a module row per
-- physical module, and a placement per slot it has been in. Before this
-- the dimm table held one row per slot, so a module replaced in its slot
-- was overwritten and could no longer be found or marked; the status a
-- person gave it lived apart, in dimm_status, keyed by part and serial.
--
-- A module is keyed by part and serial. One whose serial is blank or a
-- placeholder (see DIMMIdentifiable) is keyed by the host and slot it
-- was found in, with its part, and so can't be followed when it moves.
CREATE TABLE dimm_module (
  module_id      INTEGER PRIMARY KEY,
  key            TEXT NOT NULL UNIQUE,       -- 'CT32G56C46S5.M16D1|E9428D8F', or 'slot:<host_id>:<slot>|<part>'
  manufacturer   TEXT NOT NULL DEFAULT '',
  part           TEXT NOT NULL DEFAULT '',
  serial         TEXT NOT NULL DEFAULT '',
  size_bytes     INTEGER NOT NULL DEFAULT 0,
  ranks          INTEGER NOT NULL DEFAULT 0,
  type           TEXT NOT NULL DEFAULT '',
  total_width    INTEGER NOT NULL DEFAULT 0,
  data_width     INTEGER NOT NULL DEFAULT 0,
  status         TEXT NOT NULL DEFAULT 'ok',  -- ok|suspect|bad|shelved|retired, as for drives
  first_seen     INTEGER NOT NULL,
  last_seen      INTEGER NOT NULL
);
CREATE INDEX dimm_module_serial ON dimm_module(serial);

-- What the module showed in one slot: the speed it ran at, the EDAC
-- entries it was matched to, and EDAC's counts since boot.
CREATE TABLE dimm_placement (
  placement_id    INTEGER PRIMARY KEY,
  module_id       INTEGER NOT NULL REFERENCES dimm_module(module_id),
  host_id         INTEGER NOT NULL REFERENCES host(host_id),
  key             TEXT NOT NULL,              -- the slot, else the EDAC location
  slot            TEXT NOT NULL DEFAULT '',
  bank            TEXT NOT NULL DEFAULT '',
  speed_mts       INTEGER NOT NULL DEFAULT 0,
  edac            TEXT NOT NULL DEFAULT '',   -- "mc0/csrow2/ch2+mc0/csrow3/ch2"
  edac_type       TEXT NOT NULL DEFAULT '',
  edac_size_bytes INTEGER NOT NULL DEFAULT 0,
  edac_mode       TEXT NOT NULL DEFAULT '',
  mapping         TEXT NOT NULL DEFAULT '',
  ce              INTEGER NOT NULL DEFAULT 0, -- since boot
  ue              INTEGER NOT NULL DEFAULT 0,
  first_seen      INTEGER NOT NULL,
  last_seen       INTEGER NOT NULL,
  ended_at        INTEGER,                    -- NULL while it is there
  end_reason      TEXT NOT NULL DEFAULT ''    -- vanished | replaced
);
CREATE UNIQUE INDEX dimm_placement_open ON dimm_placement(host_id, key) WHERE ended_at IS NULL;
CREATE INDEX dimm_placement_module ON dimm_placement(module_id, first_seen);

-- Whether each serial can key a module: the same test as
-- DIMMIdentifiable (blank; all zeros or all Fs, with or without 0x;
-- SerNum and digits; the usual not-a-value strings).
CREATE TEMP TABLE dimm_ident AS
SELECT serial, NOT (
         t = ''
      OR (u != '' AND (trim(u, '0') = '' OR trim(lower(u), 'f') = ''))
      OR (lower(t) GLOB 'sernum*' AND substr(t, 7) NOT GLOB '*[^0-9]*')
      OR lower(t) IN ('unknown', 'not specified', 'none', 'na', 'n/a', 'no dimm', 'to be filled by o.e.m.')
     ) AS ok
FROM (SELECT serial, t, CASE WHEN lower(substr(t, 1, 2)) = '0x' THEN substr(t, 3) ELSE t END AS u
      FROM (SELECT serial, trim(serial) AS t FROM (
              SELECT serial FROM dimm
              UNION SELECT serial FROM dimm_status
              UNION SELECT json_extract(detail, '$.from_serial') FROM event
                WHERE kind = 'dimm_changed' AND json_extract(detail, '$.change') = 'replaced'
                  AND json_extract(detail, '$.from_serial') IS NOT NULL)));

-- Modules in the slot table now, present or gone.
INSERT INTO dimm_module (key, manufacturer, part, serial, size_bytes, ranks, type, total_width, data_width, first_seen, last_seen)
SELECT CASE WHEN i.ok THEN d.part || '|' || d.serial ELSE 'slot:' || d.host_id || ':' || d.key || '|' || d.part END AS mkey,
       MAX(d.manufacturer), d.part, d.serial, MAX(d.size_bytes), MAX(d.ranks), MAX(d.type), MAX(d.total_width), MAX(d.data_width),
       MIN(d.first_seen), MAX(d.last_seen)
FROM dimm d JOIN dimm_ident i USING (serial)
GROUP BY mkey;

INSERT INTO dimm_placement (module_id, host_id, key, slot, bank, speed_mts, edac, edac_type, edac_size_bytes, edac_mode, mapping, ce, ue, first_seen, last_seen, ended_at, end_reason)
SELECT m.module_id, d.host_id, d.key, d.slot, d.bank, d.speed_mts, d.edac, d.edac_type, d.edac_size_bytes, d.edac_mode, d.mapping, d.ce, d.ue,
       d.first_seen, d.last_seen, d.gone_at, CASE WHEN d.gone_at IS NULL THEN '' ELSE 'vanished' END
FROM dimm d JOIN dimm_ident i USING (serial)
JOIN dimm_module m ON m.key = CASE WHEN i.ok THEN d.part || '|' || d.serial ELSE 'slot:' || d.host_id || ':' || d.key || '|' || d.part END;

-- Modules replaced in their slot, which the slot table had overwritten,
-- rebuilt from their "replaced" events: slot, part and serial from the
-- event; size and first sighting from the event that showed the module
-- arriving on that host, where there is one.
CREATE TEMP TABLE dimm_replaced AS
SELECT e.host_id, e.ts,
       COALESCE(json_extract(e.detail, '$.slot'), '') AS slot,
       COALESCE(json_extract(e.detail, '$.edac'), '') AS edac,
       COALESCE(json_extract(e.detail, '$.from_part'), '') AS part,
       json_extract(e.detail, '$.from_serial') AS serial,
       COALESCE((SELECT json_extract(a.detail, '$.size_bytes') FROM event a
                 WHERE a.kind = 'dimm_changed' AND a.host_id = e.host_id AND a.ts <= e.ts
                   AND json_extract(a.detail, '$.serial') = json_extract(e.detail, '$.from_serial')
                 ORDER BY a.ts DESC LIMIT 1), 0) AS size_bytes,
       COALESCE((SELECT MIN(a.ts) FROM event a
                 WHERE a.kind = 'dimm_changed' AND a.host_id = e.host_id AND a.ts <= e.ts
                   AND json_extract(a.detail, '$.serial') = json_extract(e.detail, '$.from_serial')), e.ts) AS first_seen
FROM event e JOIN dimm_ident i ON i.serial = json_extract(e.detail, '$.from_serial')
WHERE e.kind = 'dimm_changed' AND json_extract(e.detail, '$.change') = 'replaced' AND i.ok;

INSERT INTO dimm_module (key, part, serial, size_bytes, first_seen, last_seen)
SELECT part || '|' || serial, part, serial, MAX(size_bytes), MIN(first_seen), MAX(ts)
FROM dimm_replaced GROUP BY part, serial
ON CONFLICT (key) DO UPDATE SET first_seen = MIN(first_seen, excluded.first_seen), last_seen = MAX(last_seen, excluded.last_seen),
  size_bytes = CASE WHEN size_bytes = 0 THEN excluded.size_bytes ELSE size_bytes END;

INSERT INTO dimm_placement (module_id, host_id, key, slot, edac, first_seen, last_seen, ended_at, end_reason)
SELECT m.module_id, r.host_id, CASE WHEN r.slot != '' THEN r.slot ELSE r.edac END, r.slot, r.edac, r.first_seen, r.ts, r.ts, 'replaced'
FROM dimm_replaced r JOIN dimm_module m ON m.key = r.part || '|' || r.serial;

-- Statuses move onto their modules. A status for a module never seen
-- (there should be none) keeps a module row of its own rather than being
-- lost.
INSERT INTO dimm_module (key, part, serial, first_seen, last_seen)
SELECT s.part || '|' || s.serial, s.part, s.serial, 0, 0 FROM dimm_status s
WHERE true ON CONFLICT (key) DO NOTHING;
UPDATE dimm_module SET status = (SELECT s.status FROM dimm_status s WHERE s.part || '|' || s.serial = dimm_module.key)
WHERE key IN (SELECT part || '|' || serial FROM dimm_status);

-- Count growth belongs to the placement it was counted on; samples from
-- modules already gone from their slot were never shown again.
CREATE TABLE dimm_sample_new (
  placement_id   INTEGER NOT NULL REFERENCES dimm_placement(placement_id),
  ts             INTEGER NOT NULL,
  ce             INTEGER NOT NULL DEFAULT 0,
  ue             INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (placement_id, ts)
);
INSERT INTO dimm_sample_new (placement_id, ts, ce, ue)
SELECT p.placement_id, s.ts, s.ce, s.ue
FROM dimm_sample s JOIN dimm_placement p ON p.host_id = s.host_id AND p.key = s.key AND p.end_reason != 'replaced' AND s.ts >= p.first_seen;
DROP TABLE dimm_sample;
ALTER TABLE dimm_sample_new RENAME TO dimm_sample;

DROP TABLE dimm;
DROP TABLE dimm_status;
DROP TABLE dimm_ident;
DROP TABLE dimm_replaced;
