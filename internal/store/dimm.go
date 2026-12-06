package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// dimmRow is a placement joined to its module.
type dimmRow struct {
	DIMM
	placementID, moduleID int64
	firstSeen, lastSeen   int64
	ended                 sql.NullInt64
}

// dimmFrom is the tables dimmColumns reads: a placement and its module.
const dimmFrom = `dimm_placement p JOIN dimm_module m USING (module_id)`

const dimmColumns = `p.placement_id, p.module_id, p.key, p.slot, p.bank, m.size_bytes, m.ranks, m.type, p.speed_mts, m.manufacturer, m.part, m.serial, p.edac, p.edac_type, p.edac_size_bytes, p.mapping, p.ce, p.ue, m.total_width, m.data_width, p.edac_mode, p.first_seen, p.last_seen, p.ended_at`

func scanDIMM(rows interface{ Scan(...any) error }, extra ...any) (dimmRow, error) {
	var d dimmRow
	var key string
	err := rows.Scan(append([]any{&d.placementID, &d.moduleID, &key, &d.Slot, &d.Bank, &d.SizeBytes, &d.Ranks, &d.Type, &d.SpeedMTs, &d.Manufacturer, &d.Part, &d.Serial, &d.EDAC, &d.EDACType, &d.EDACBytes, &d.Mapping, &d.CE, &d.UE, &d.TotalWidth, &d.DataWidth, &d.EDACMode, &d.firstSeen, &d.lastSeen, &d.ended}, extra...)...)
	return d, err
}

// openDIMMs returns the host's present placements by slot key.
func (t *tx) openDIMMs(hostID int64) (map[string]dimmRow, error) {
	rows, err := t.QueryContext(t.ctx, `SELECT `+dimmColumns+` FROM `+dimmFrom+` WHERE p.host_id = ? AND p.ended_at IS NULL`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]dimmRow{}
	for rows.Next() {
		d, err := scanDIMM(rows)
		if err != nil {
			return nil, err
		}
		out[d.Key()] = d
	}
	return out, rows.Err()
}

// dimmModuleKey is the key a module is tracked by: its part and serial,
// or, when the serial can't tell it apart from others, the host and slot
// it was found in with its part. shared says the part and serial are on
// more than one module in this report: soldered memory often gives every
// package the same serial (r3's LPDDR5 all report 20000000), which no
// pattern for placeholders can know.
func dimmModuleKey(hostID int64, d DIMM, shared bool) string {
	if DIMMIdentifiable(d.Serial) && !shared {
		return d.Part + "|" + d.Serial
	}
	return fmt.Sprintf("slot:%d:%s|%s", hostID, d.Key(), d.Part)
}

// upsertDIMMModule records the module d describes, seen now, and returns
// its id; shared is as for dimmModuleKey. What the module says about
// itself (size, ranks, widths) is refreshed from the report.
func (t *tx) upsertDIMMModule(hostID int64, d DIMM, shared bool) (int64, error) {
	var id int64
	err := t.QueryRowContext(t.ctx, `
		INSERT INTO dimm_module (key, manufacturer, part, serial, size_bytes, ranks, type, total_width, data_width, first_seen, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET manufacturer = excluded.manufacturer, size_bytes = excluded.size_bytes, ranks = excluded.ranks, type = excluded.type,
			total_width = excluded.total_width, data_width = excluded.data_width, last_seen = excluded.last_seen
		RETURNING module_id`,
		dimmModuleKey(hostID, d, shared), d.Manufacturer, d.Part, d.Serial, d.SizeBytes, d.Ranks, d.Type, d.TotalWidth, d.DataWidth, t.obs, t.obs).Scan(&id)
	return id, err
}

// endDIMMPlacement closes a placement as of this report.
func (t *tx) endDIMMPlacement(id int64, reason string) error {
	_, err := t.ExecContext(t.ctx, `UPDATE dimm_placement SET ended_at = ?, end_reason = ? WHERE placement_id = ?`, t.obs, reason, id)
	return err
}

// ingestDIMMs folds the report's memory modules into the host's
// placements: a module appearing in a slot, vanishing from it, or being
// replaced there by another (its serial changed) ends or opens a
// placement and is a dimm_changed event. EDAC counts that grew since the
// last report leave a sample and, once per module per day, a
// memory_errors event. The counts count since boot, so the first report
// from a new boot (by boot id) restarts them. A report with no modules at
// all (an older agent, a host that describes none) changes nothing.
func (t *tx) ingestDIMMs(host *hostRow, r Report) error {
	if len(r.DIMMs) == 0 {
		return nil
	}
	fresh := false
	if r.Host.BootID != "" {
		var boot string
		if err := t.QueryRowContext(t.ctx, `SELECT dimm_boot_id FROM host WHERE host_id = ?`, host.id).Scan(&boot); err != nil {
			return err
		}
		if boot != r.Host.BootID {
			fresh = boot != ""
			if _, err := t.ExecContext(t.ctx, `UPDATE host SET dimm_boot_id = ? WHERE host_id = ?`, r.Host.BootID, host.id); err != nil {
				return err
			}
		}
	}
	if r.MemTotalBytes > 0 {
		if _, err := t.ExecContext(t.ctx, `UPDATE host SET mem_total_bytes = ? WHERE host_id = ?`, r.MemTotalBytes, host.id); err != nil {
			return err
		}
	}
	if r.MemCorrection != "" {
		if _, err := t.ExecContext(t.ctx, `UPDATE host SET mem_correction = ? WHERE host_id = ?`, r.MemCorrection, host.id); err != nil {
			return err
		}
	}
	open, err := t.openDIMMs(host.id)
	if err != nil {
		return err
	}
	// How many slots report each part and serial.
	slots := map[string]map[string]bool{}
	for _, d := range r.DIMMs {
		id := d.Part + "|" + d.Serial
		if slots[id] == nil {
			slots[id] = map[string]bool{}
		}
		slots[id][d.Key()] = true
	}
	seen := map[string]bool{}
	for _, d := range r.DIMMs {
		key := d.Key()
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		moduleID, err := t.upsertDIMMModule(host.id, d, len(slots[d.Part+"|"+d.Serial]) > 1)
		if err != nil {
			return err
		}
		p, ok := open[key]
		if ok && p.moduleID != moduleID && (p.Serial == "" || d.Serial == "") {
			// One report with no serial at all (an older agent, a
			// firmware hiccup) is not a different module: keep the
			// placement and follow the report's idea of the module.
			if _, err := t.ExecContext(t.ctx, `UPDATE dimm_placement SET module_id = ? WHERE placement_id = ?`, moduleID, p.placementID); err != nil {
				return err
			}
			p.moduleID = moduleID
		}
		detail := map[string]any{"slot": d.Slot, "edac": d.EDAC, "serial": d.Serial, "part": d.Part, "size_bytes": d.SizeBytes}
		switch {
		case !ok:
			detail["change"] = "appeared"
			if err := t.event(EventDimmChanged, 0, host.id, detail, "report", 0); err != nil {
				return err
			}
		case p.moduleID != moduleID:
			// A new module in the slot: the old one's placement ends, and
			// the new one starts its own, with its own counts.
			if err := t.endDIMMPlacement(p.placementID, "replaced"); err != nil {
				return err
			}
			detail["change"], detail["from_serial"], detail["from_part"] = "replaced", p.Serial, p.Part
			if err := t.event(EventDimmChanged, 0, host.id, detail, "report", 0); err != nil {
				return err
			}
			ok = false
		default:
			// Counts since boot, compared within one boot only.
			if !fresh && d.CE >= p.CE && d.UE >= p.UE && (d.CE > p.CE || d.UE > p.UE) {
				grewCE, grewUE := d.CE-p.CE, d.UE-p.UE
				if _, err := t.ExecContext(t.ctx, `INSERT OR REPLACE INTO dimm_sample (placement_id, ts, ce, ue) VALUES (?, ?, ?, ?)`, p.placementID, t.obs, grewCE, grewUE); err != nil {
					return err
				}
				if err := t.memoryErrorsWarning(host.id, key, d, grewCE, grewUE); err != nil {
					return err
				}
			}
			if _, err := t.ExecContext(t.ctx, `
				UPDATE dimm_placement SET slot = ?, bank = ?, speed_mts = ?, edac = ?, edac_type = ?, edac_size_bytes = ?, edac_mode = ?, mapping = ?, ce = ?, ue = ?, last_seen = ?
				WHERE placement_id = ?`,
				d.Slot, d.Bank, d.SpeedMTs, d.EDAC, d.EDACType, d.EDACBytes, d.EDACMode, d.Mapping, d.CE, d.UE, t.obs, p.placementID); err != nil {
				return err
			}
		}
		if !ok {
			if _, err := t.ExecContext(t.ctx, `
				INSERT INTO dimm_placement (module_id, host_id, key, slot, bank, speed_mts, edac, edac_type, edac_size_bytes, edac_mode, mapping, ce, ue, first_seen, last_seen)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				moduleID, host.id, key, d.Slot, d.Bank, d.SpeedMTs, d.EDAC, d.EDACType, d.EDACBytes, d.EDACMode, d.Mapping, d.CE, d.UE, t.obs, t.obs); err != nil {
				return err
			}
		}
	}
	for key, p := range open {
		if seen[key] {
			continue
		}
		if err := t.endDIMMPlacement(p.placementID, "vanished"); err != nil {
			return err
		}
		detail := map[string]any{"change": "vanished", "slot": p.Slot, "edac": p.EDAC, "serial": p.Serial, "part": p.Part, "size_bytes": p.SizeBytes, "last_seen": p.lastSeen}
		if err := t.event(EventDimmChanged, 0, host.id, detail, "report", 0); err != nil {
			return err
		}
	}
	return nil
}

// memoryErrorsWarning records one memory_errors event per module and UTC
// day, with the growth that triggered it and the totals since boot.
func (t *tx) memoryErrorsWarning(hostID int64, key string, d DIMM, grewCE, grewUE uint64) error {
	day := time.Unix(t.obs, 0).UTC().Truncate(24 * time.Hour)
	var n int
	if err := t.QueryRowContext(t.ctx, `SELECT COUNT(*) FROM event WHERE kind = ? AND host_id = ? AND ts >= ? AND ts < ? AND detail LIKE ?`,
		EventMemoryErrors, hostID, day.Unix(), day.Add(24*time.Hour).Unix(), fmt.Sprintf(`%%"key":"%s"%%`, key)).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	detail := map[string]any{"key": key, "label": dimmLabel(d), "slot": d.Slot, "edac": d.EDAC, "serial": d.Serial, "part": d.Part, "mapping": d.Mapping,
		"grew": map[string]uint64{"ce": grewCE, "ue": grewUE}, "total": map[string]uint64{"ce": d.CE, "ue": d.UE}}
	return t.event(EventMemoryErrors, 0, hostID, detail, "report", 0)
}

// dimmForEDAC finds the present module whose EDAC location list contains
// loc ("mc0/csrow3/ch1"), for naming a hardware_error event.
func (t *tx) dimmForEDAC(hostID int64, loc string) (DIMM, bool) {
	if loc == "" {
		return DIMM{}, false
	}
	row := t.QueryRowContext(t.ctx, `SELECT `+dimmColumns+` FROM `+dimmFrom+` WHERE p.host_id = ? AND p.ended_at IS NULL AND ('+' || p.edac || '+') LIKE ? LIMIT 1`, hostID, "%+"+loc+"+%")
	d, err := scanDIMM(row)
	if err != nil {
		return DIMM{}, false
	}
	return d.DIMM, true
}

// DIMMRow is one module on one host with what the server has counted.
type DIMMRow struct {
	Hostname  string
	DIMM      DIMM
	FirstSeen time.Time
	LastSeen  time.Time
	CEDay     uint64 // growth counted in the last 24 h
	UEDay     uint64
	LastError time.Time // when a count last grew; zero if never
	Status    string    // a person's status for the module; ok when none was set
}

// Problem reports whether the module needs attention: any uncorrected
// error since boot, corrected errors in the last day, or a person
// marked it suspect or bad.
func (r DIMMRow) Problem() bool {
	return r.DIMM.UE > 0 || r.UEDay > 0 || r.CEDay > 0 || r.Status == StatusSuspect || r.Status == StatusBad
}

// ListDIMMs returns every present module, problems first, then by host
// and slot. host narrows to one host; problems keeps only the ones
// Problem() is true for.
func (s *Store) ListDIMMs(ctx context.Context, host string, problems bool) ([]DIMMRow, error) {
	where, args := `WHERE p.ended_at IS NULL AND h.merged_into IS NULL`, []any{}
	if host != "" {
		h, err := s.ResolveHost(ctx, host)
		if err != nil {
			return nil, err
		}
		where += ` AND p.host_id = ?`
		args = append(args, h.ID)
	}
	dayAgo := s.now().Add(-24 * time.Hour).Unix()
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+dimmColumns+`, h.hostname,
		  COALESCE((SELECT SUM(ce) FROM dimm_sample x WHERE x.placement_id = p.placement_id AND x.ts >= ?), 0),
		  COALESCE((SELECT SUM(ue) FROM dimm_sample x WHERE x.placement_id = p.placement_id AND x.ts >= ?), 0),
		  (SELECT MAX(ts) FROM dimm_sample x WHERE x.placement_id = p.placement_id),
		  m.status
		FROM `+dimmFrom+` JOIN host h ON h.host_id = p.host_id `+where+` ORDER BY h.hostname, p.slot, p.edac`, append([]any{dayAgo, dayAgo}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DIMMRow
	for rows.Next() {
		var r DIMMRow
		var last sql.NullInt64
		d, err := scanDIMM(rows, &r.Hostname, &r.CEDay, &r.UEDay, &last, &r.Status)
		if err != nil {
			return nil, err
		}
		r.DIMM, r.FirstSeen, r.LastSeen, r.LastError = d.DIMM, time.Unix(d.firstSeen, 0).UTC(), time.Unix(d.lastSeen, 0).UTC(), unix(last)
		if problems && !r.Problem() {
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		pi, pj := out[i].Problem(), out[j].Problem()
		if pi != pj {
			return pi
		}
		return false
	})
	return out, nil
}

// MemorySummary is one host's memory three ways; see the proto.
type MemorySummary struct {
	Hostname                                         string
	KernelBytes, FirmwareBytes, EDACBytes, Unmatched uint64
	Modules                                          int
	Correction                                       string // the firmware's, for the array
	EDACMode                                         string // what EDAC reports on the modules
	ECCModules                                       int    // modules whose widths say check bits (72/64, 80/64)
	PlainModules                                     int    // modules whose widths say none (64/64); the rest are unknown
	Note                                             string
}

// MemorySummaries checks each host's module list against the kernel's
// total: the EDAC total should equal the firmware's, and the kernel's
// should be a little under it (reserved memory), but not far under and
// never over. host narrows to one.
func (s *Store) MemorySummaries(ctx context.Context, host string) ([]MemorySummary, error) {
	where, args := `WHERE h.merged_into IS NULL`, []any{}
	if host != "" {
		h, err := s.ResolveHost(ctx, host)
		if err != nil {
			return nil, err
		}
		where += ` AND h.host_id = ?`
		args = append(args, h.ID)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT h.host_id, h.hostname, h.mem_total_bytes, h.mem_correction,
		  COALESCE(SUM(CASE WHEN p.slot != '' THEN m.size_bytes END), 0),
		  COALESCE(SUM(CASE WHEN p.slot != '' THEN p.edac_size_bytes END), 0),
		  COALESCE(SUM(CASE WHEN p.slot = '' THEN p.edac_size_bytes END), 0),
		  COUNT(CASE WHEN p.slot != '' THEN 1 END),
		  COUNT(CASE WHEN p.slot != '' AND m.data_width IN (32, 64) AND m.total_width - m.data_width IN (8, 16) THEN 1 END),
		  COUNT(CASE WHEN p.slot != '' AND m.data_width IN (32, 64) AND m.total_width = m.data_width THEN 1 END),
		  COALESCE(MAX(p.edac_mode), '')
		FROM host h JOIN dimm_placement p ON p.host_id = h.host_id AND p.ended_at IS NULL JOIN dimm_module m ON m.module_id = p.module_id `+where+` GROUP BY h.host_id ORDER BY h.hostname`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemorySummary
	var ids []int64
	for rows.Next() {
		var m MemorySummary
		var id int64
		if err := rows.Scan(&id, &m.Hostname, &m.KernelBytes, &m.Correction, &m.FirmwareBytes, &m.EDACBytes, &m.Unmatched, &m.Modules, &m.ECCModules, &m.PlainModules, &m.EDACMode); err != nil {
			return nil, err
		}
		out = append(out, m)
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		odd, err := s.oddSizedDIMMs(ctx, ids[i])
		if err != nil {
			return nil, err
		}
		out[i].Note = memoryNote(out[i], odd)
	}
	return out, nil
}

// oddDIMM is a module whose firmware size and matched EDAC size differ.
type oddDIMM struct {
	Slot                 string
	SizeBytes, EDACBytes uint64
}

func (s *Store) oddSizedDIMMs(ctx context.Context, hostID int64) ([]oddDIMM, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.slot, m.size_bytes, p.edac_size_bytes FROM `+dimmFrom+` WHERE p.host_id = ? AND p.ended_at IS NULL AND p.slot != '' AND p.edac != '' AND p.edac_size_bytes != m.size_bytes ORDER BY p.slot`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []oddDIMM
	for rows.Next() {
		var d oddDIMM
		if err := rows.Scan(&d.Slot, &d.SizeBytes, &d.EDACBytes); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// memoryNote says what disagrees, or nothing. A module the firmware
// sizes below what EDAC sees is the telling case: the memory controller
// still decodes every rank, but the firmware mapped one out, at boot
// (training failed on it) or by design (rank sparing). Matching errors
// show as a module sized above EDAC (too few entries) or as a total
// difference no single module explains.
func memoryNote(m MemorySummary, odd []oddDIMM) string {
	var notes []string
	explained := false
	for _, d := range odd {
		explained = true
		switch {
		case d.EDACBytes > d.SizeBytes:
			notes = append(notes, fmt.Sprintf("%s shows %s to the firmware but %s to EDAC: a rank is disabled or mapped out", d.Slot, gib(d.SizeBytes), gib(d.EDACBytes)))
		default:
			notes = append(notes, fmt.Sprintf("%s shows %s to the firmware but %s to EDAC: matched to too few entries", d.Slot, gib(d.SizeBytes), gib(d.EDACBytes)))
		}
	}
	if m.EDACBytes > 0 && m.EDACBytes != m.FirmwareBytes && !explained {
		notes = append(notes, "EDAC's total differs from the firmware's: some module is matched to the wrong entries")
	}
	if m.Unmatched > 0 {
		notes = append(notes, "EDAC lists memory no slot was matched to")
	}
	if m.KernelBytes > 0 && m.FirmwareBytes > 0 {
		switch {
		case m.KernelBytes > m.FirmwareBytes:
			notes = append(notes, "the kernel sees more than the firmware lists: a module is missing from the list")
		case m.KernelBytes*100 < m.FirmwareBytes*90:
			notes = append(notes, "the kernel sees less than 90% of what the firmware lists: a module may be disabled or mapped out")
		}
	}
	// ECC. A correction mode from EDAC settles it: the kernel is
	// correcting, whatever the firmware's tables say about widths (a
	// switch's firmware reports 64/64 on modules it corrects in chipkill
	// mode). Without EDAC, modules with check bits on an array the
	// firmware says has no correction is ECC fitted but not on, and a mix
	// of ECC and plain modules runs without. The firmware claiming ECC on
	// modules whose widths say none is two of its tables disagreeing,
	// which the listing shows and nothing here can settle.
	if m.EDACMode == "" {
		switch {
		case m.ECCModules > 0 && m.Correction == "none":
			notes = append(notes, "the modules carry ECC bits but the firmware reports no error correction: ECC is fitted but not on")
		case m.ECCModules > 0 && m.PlainModules > 0:
			notes = append(notes, "ECC and non-ECC modules are mixed, so the array runs without ECC")
		}
	}
	return strings.Join(notes, "; ")
}

// gib formats bytes in binary gigabytes for notes.
func gib(b uint64) string {
	if b%(1<<30) == 0 {
		return fmt.Sprintf("%d GB", b>>30)
	}
	return fmt.Sprintf("%.1f GB", float64(b)/float64(1<<30))
}

// dimmLabel is a short name for a module in messages: its slot, else
// its EDAC location.
func dimmLabel(d DIMM) string {
	if d.Slot != "" {
		return d.Slot
	}
	return strings.SplitN(d.EDAC, "+", 2)[0]
}
