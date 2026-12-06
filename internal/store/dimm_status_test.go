package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDIMMIdentifiable(t *testing.T) {
	for _, tt := range []struct {
		serial string
		want   bool
	}{
		{"F41B398A", true},
		{"80CE042542F50C0000", true},
		{"0x0000ABCD", true},
		{"", false},
		{"   ", false},
		{"00000000", false},
		{"0x00000000", false},
		{"FFFFFFFF", false},
		{"SerNum0", false},
		{"Unknown", false},
		{"Not Specified", false},
		{"NO DIMM", false},
		{"To Be Filled By O.E.M.", false},
	} {
		if got := DIMMIdentifiable(tt.serial); got != tt.want {
			t.Errorf("DIMMIdentifiable(%q) = %v, want %v", tt.serial, got, tt.want)
		}
	}
}

// TestAnnotateDIMM: a module is marked by serial, prefix, PART/SERIAL or
// HOST:SLOT; the status shows in ListDIMMs and makes it a problem; it
// follows the module to another host; a module with a placeholder serial
// can't be marked.
func TestAnnotateDIMM(t *testing.T) {
	h := newHarness(t)
	dimms := []DIMM{
		{Slot: "DIMM 0 (P0 CHANNEL A)", Bank: "P0 CHANNEL A", SizeBytes: 16 << 30, Type: "DDR5", Part: "CBD48S40BS8MA-16", Serial: "F41B398A"},
		{Slot: "DIMM 0 (P0 CHANNEL B)", Bank: "P0 CHANNEL B", SizeBytes: 16 << 30, Type: "DDR5", Part: "CBD48S40BS8MA-16", Serial: "F31ADEAD"},
		{Slot: "DIMM 1 (P0 CHANNEL A)", Bank: "P0 CHANNEL A", SizeBytes: 16 << 30, Type: "DDR5", Part: "CMSX16", Serial: "00000000"},
	}
	r := Report{Host: hostA, ObservedAt: h.now, Devices: []ReportDevice{devX}, Complete: true, DIMMs: dimms}
	h.submit(r)

	ev, err := h.s.AnnotateDIMM(h.ctx, "F41B398A", StatusSuspect, "panicked; x265 output varies", "scott")
	if err != nil {
		t.Fatalf("AnnotateDIMM(serial) = %v", err)
	}
	if d := detail(t, ev); ev.Kind != EventDimmStatusChanged || ev.Hostname != "storage1" || d["previous"] != StatusOK || d["status"] != StatusSuspect || d["slot"] != "DIMM 0 (P0 CHANNEL A)" || ev.Source != "user:scott" {
		t.Errorf("event = %+v", ev)
	}
	// HOST:SLOT by unambiguous prefix, and a note.
	if _, err := h.s.AnnotateDIMM(h.ctx, "storage1:dimm 0 (p0 channel b", StatusSuspect, "", "scott"); err != nil {
		t.Fatalf("AnnotateDIMM(HOST:SLOT prefix) = %v", err)
	}
	if ev, err := h.s.AnnotateDIMM(h.ctx, "CBD48S40BS8MA-16/F31ADEAD", "", "pulled from a crashing box", "scott"); err != nil || ev.Kind != EventDimmNote {
		t.Fatalf("AnnotateDIMM(PART/SERIAL note) = %+v, %v", ev, err)
	}

	rows, err := h.s.ListDIMMs(h.ctx, "", true)
	if err != nil || len(rows) != 2 {
		t.Fatalf("problems = %+v, %v; want the two marked modules", rows, err)
	}
	for _, r := range rows {
		if r.Status != StatusSuspect || !r.Problem() {
			t.Errorf("%s: status %q, problem %v", r.DIMM.Serial, r.Status, r.Problem())
		}
	}
	all, _ := h.s.ListDIMMs(h.ctx, "", false)
	if len(all) != 3 || all[2].Status != StatusOK || all[2].Problem() {
		t.Errorf("unmarked module = %+v", all[len(all)-1])
	}

	for _, tt := range []struct {
		ref, status, note string
		want              error
		text              string
	}{
		{"storage1:DIMM 1", StatusBad, "", ErrNoSerial, ""},
		{"00000000", StatusBad, "", ErrNotFound, ""},
		{"NOPE", StatusBad, "", ErrNotFound, ""},
		{"storage1:DIMM 0", StatusBad, "", nil, "matches 2"},
		{"F41B398A", "broken", "", nil, "is not one of"},
		{"F41B398A", "", "", nil, "nothing to record"},
	} {
		_, err := h.s.AnnotateDIMM(h.ctx, tt.ref, tt.status, tt.note, "scott")
		if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) || (tt.text != "" && !strings.Contains(err.Error(), tt.text)) {
			t.Errorf("AnnotateDIMM(%q, %q) = %v, want %v %q", tt.ref, tt.status, err, tt.want, tt.text)
		}
	}

	// The module moves to another host: its status goes with it.
	h.advance(time.Hour)
	r.ObservedAt, r.DIMMs = h.now, dimms[1:]
	h.submit(r)
	h.submit(Report{Host: hostB, ObservedAt: h.now, Devices: []ReportDevice{devY}, Complete: true, DIMMs: dimms[:1]})
	rows, _ = h.s.ListDIMMs(h.ctx, "backup", false)
	if len(rows) != 1 || rows[0].Status != StatusSuspect {
		t.Errorf("backup's modules = %+v; want F41B398A still suspect", rows)
	}

	d, err := h.s.GetDIMM(h.ctx, "f41b")
	if err != nil {
		t.Fatalf("GetDIMM = %v", err)
	}
	if d.Status != StatusSuspect || len(d.Places) != 2 || d.Places[0].Hostname != "backup" || !d.Places[0].GoneAt.IsZero() || d.Places[1].Hostname != "storage1" || d.Places[1].GoneAt.IsZero() {
		t.Errorf("GetDIMM = %+v", d)
	}
	var kinds []string
	for _, e := range d.Events {
		kinds = append(kinds, e.Kind)
	}
	if got := strings.Join(kinds, " "); !strings.Contains(got, EventDimmStatusChanged) || strings.Contains(got, EventDimmNote) || strings.Count(got, EventDimmChanged) != 3 {
		// appeared on storage1, vanished from it, appeared on backup; the
		// note was about the other module.
		t.Errorf("GetDIMM events = %s", got)
	}

	// Marking it ok again records the previous status.
	if ev, err := h.s.AnnotateDIMM(h.ctx, "F41B398A", StatusOK, "memtest clean", "scott"); err != nil || detail(t, ev)["previous"] != StatusSuspect || ev.Hostname != "backup" {
		t.Errorf("mark ok = %+v, %v", ev, err)
	}
}

func detail(t *testing.T, e Event) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(e.Detail), &d); err != nil {
		t.Fatalf("event detail %q: %v", e.Detail, err)
	}
	return d
}

// TestReplacedDIMMStaysFindable: a module replaced in its slot, or
// pulled and followed later by a different module, keeps its placement:
// it can still be looked up and marked by its serial, and GetDIMM lists
// the slot it left. The slot itself shows only the module in it now.
func TestReplacedDIMMStaysFindable(t *testing.T) {
	h := newHarness(t)
	kingston := []DIMM{
		{Slot: "DIMM 0 (P0 CHANNEL A)", Bank: "P0 CHANNEL A", SizeBytes: 16 << 30, Type: "DDR5", Part: "CBD48S40BS8MA-16", Serial: "F41B398A"},
		{Slot: "DIMM 0 (P0 CHANNEL B)", Bank: "P0 CHANNEL B", SizeBytes: 16 << 30, Type: "DDR5", Part: "CBD48S40BS8MA-16", Serial: "F31ADEAD"},
	}
	r := Report{Host: hostA, ObservedAt: h.now, Devices: []ReportDevice{devX}, Complete: true, DIMMs: kingston}
	h.submit(r)
	if _, err := h.s.AnnotateDIMM(h.ctx, "F31ADEAD", StatusSuspect, "memtest fails", "scott"); err != nil {
		t.Fatalf("AnnotateDIMM before replacement = %v", err)
	}

	// Both replaced in place.
	h.advance(time.Hour)
	gskill := []DIMM{
		{Slot: "DIMM 0 (P0 CHANNEL A)", Bank: "P0 CHANNEL A", SizeBytes: 16 << 30, Type: "DDR5", Part: "F5-5600S4040A16G", Serial: "D55E2CF0"},
		{Slot: "DIMM 0 (P0 CHANNEL B)", Bank: "P0 CHANNEL B", SizeBytes: 16 << 30, Type: "DDR5", Part: "F5-5600S4040A16G", Serial: "D95146F8"},
	}
	r.ObservedAt, r.DIMMs = h.now, gskill
	h.submit(r)
	replacedAt := h.now

	rows, err := h.s.ListDIMMs(h.ctx, "storage1", false)
	if err != nil || len(rows) != 2 || rows[0].DIMM.Serial != "D55E2CF0" || rows[1].DIMM.Serial != "D95146F8" || !rows[1].FirstSeen.Equal(replacedAt) {
		t.Errorf("ListDIMMs after replacement = %+v, %v; want only the new modules, first seen now", rows, err)
	}
	ev, err := h.s.AnnotateDIMM(h.ctx, "F31ADEAD", StatusBad, "pulled", "scott")
	if err != nil {
		t.Fatalf("AnnotateDIMM(replaced module) = %v", err)
	}
	if d := detail(t, ev); ev.Hostname != "storage1" || d["previous"] != StatusSuspect || d["status"] != StatusBad || d["slot"] != "DIMM 0 (P0 CHANNEL B)" {
		t.Errorf("event = %+v", ev)
	}
	d, err := h.s.GetDIMM(h.ctx, "F31A")
	if err != nil {
		t.Fatalf("GetDIMM(replaced module) = %v", err)
	}
	if d.Status != StatusBad || len(d.Places) != 1 || d.Places[0].Hostname != "storage1" || d.Places[0].DIMM.Slot != "DIMM 0 (P0 CHANNEL B)" || !d.Places[0].GoneAt.Equal(replacedAt) || d.Places[0].DIMM.SizeBytes != 16<<30 {
		t.Errorf("GetDIMM = %+v", d)
	}
	if n := h.count(`SELECT COUNT(*) FROM dimm_placement WHERE end_reason = 'replaced'`); n != 2 {
		t.Errorf("replaced placements = %d, want 2", n)
	}
	// HOST:SLOT still means the module in the slot now.
	if m, err := h.s.ResolveDIMM(h.ctx, "storage1:DIMM 0 (P0 CHANNEL B)"); err != nil || m.Serial != "D95146F8" {
		t.Errorf("ResolveDIMM(HOST:SLOT) = %+v, %v; want the new module", m, err)
	}

	// Pulled, then a different module in the empty slot a report later:
	// the pulled one keeps the time it was found gone.
	h.advance(time.Hour)
	r.ObservedAt, r.DIMMs = h.now, gskill[1:]
	h.submit(r)
	pulledAt := h.now
	h.advance(time.Hour)
	r.ObservedAt, r.DIMMs = h.now, []DIMM{{Slot: "DIMM 0 (P0 CHANNEL A)", Bank: "P0 CHANNEL A", SizeBytes: 32 << 30, Type: "DDR5", Part: "CT32G56C46S5.M16D1", Serial: "E9428D8F"}, gskill[1]}
	h.submit(r)
	d, err = h.s.GetDIMM(h.ctx, "D55E2CF0")
	if err != nil {
		t.Fatalf("GetDIMM(pulled module) = %+v", err)
	}
	if len(d.Places) != 1 || !d.Places[0].GoneAt.Equal(pulledAt) {
		t.Errorf("GetDIMM(pulled module) = %+v; want gone at %v", d, pulledAt)
	}
	// The module that stayed has one placement throughout.
	if n := h.count(`SELECT COUNT(*) FROM dimm_placement p JOIN dimm_module m USING (module_id) WHERE m.serial = 'D95146F8'`); n != 1 {
		t.Errorf("D95146F8 has %d placements; it never left", n)
	}
}

// TestDIMMPlaceholderSerials: modules whose serial can't tell them apart
// are tracked per host and slot, so two in different slots or on
// different hosts stay apart, and one replaced by another of the same
// part in the same slot is the same module as far as anyone can tell.
func TestDIMMPlaceholderSerials(t *testing.T) {
	h := newHarness(t)
	plain := func(slot string) DIMM {
		return DIMM{Slot: slot, SizeBytes: 8 << 30, Type: "DDR4", Part: "CMSX16", Serial: "00000000"}
	}
	h.submit(Report{Host: hostA, ObservedAt: h.now, Devices: []ReportDevice{devX}, Complete: true, DIMMs: []DIMM{plain("A1"), plain("B1")}})
	h.submit(Report{Host: hostB, ObservedAt: h.now, Devices: []ReportDevice{devY}, Complete: true, DIMMs: []DIMM{plain("A1")}})
	if n := h.count(`SELECT COUNT(*) FROM dimm_module`); n != 3 {
		t.Errorf("modules = %d, want 3: one per host and slot", n)
	}
	if _, err := h.s.ResolveDIMM(h.ctx, "00000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ResolveDIMM(placeholder serial) = %v, want not found", err)
	}
	if _, err := h.s.ResolveDIMM(h.ctx, "storage1:A1"); !errors.Is(err, ErrNoSerial) {
		t.Errorf("ResolveDIMM(storage1:A1) = %v, want ErrNoSerial", err)
	}
}

// TestDIMMModuleMigration: migration 020 turns the slot table into
// modules and placements. Modules keep their status, placeholder serials
// are keyed by slot, samples follow their placement, and a module the
// slot table had overwritten is rebuilt from its "replaced" event.
func TestDIMMModuleMigration(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	now := time.Date(2026, 11, 13, 14, 6, 0, 0, time.UTC)
	s := &Store{db: db, now: func() time.Time { return now }}
	ctx := context.Background()
	if err := s.migrateTo(ctx, 19); err != nil {
		t.Fatal(err)
	}
	arrived, replaced, gone := now.Add(-48*time.Hour).Unix(), now.Unix(), now.Add(-time.Hour).Unix()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO host (host_id, machine_id, hostname, first_seen) VALUES (1, 'aaaa', 'render2', ?)`, []any{arrived}},
		// The G.Skill pair now in the slots; one Kingston's "replaced"
		// event is all that is left of it.
		{`INSERT INTO dimm (host_id, key, slot, size_bytes, type, part, serial, ce, first_seen, last_seen) VALUES (1, 'DIMM 0 (P0 CHANNEL A)', 'DIMM 0 (P0 CHANNEL A)', 17179869184, 'DDR5', 'F5-5600S4040A16G', 'D55E2CF0', 3, ?, ?)`, []any{replaced, replaced}},
		{`INSERT INTO dimm (host_id, key, slot, size_bytes, type, part, serial, first_seen, last_seen, gone_at) VALUES (1, 'DIMM 1', 'DIMM 1', 8589934592, 'DDR4', 'CMSX16', '0x00000000', ?, ?, ?)`, []any{arrived, gone, gone}},
		{`INSERT INTO dimm_status (part, serial, status) VALUES ('CBD48S40BS8MA-16', 'F31ADEAD', 'suspect'), ('F5-5600S4040A16G', 'D55E2CF0', 'shelved')`, nil},
		{`INSERT INTO dimm_sample (host_id, key, ts, ce, ue) VALUES (1, 'DIMM 0 (P0 CHANNEL A)', ?, 3, 0), (1, 'DIMM 0 (P0 CHANNEL A)', ?, 9, 0)`, []any{replaced, arrived}},
		{`INSERT INTO event (ts, kind, host_id, detail, source) VALUES (?, 'dimm_changed', 1, '{"change":"appeared","slot":"DIMM 0 (P0 CHANNEL A)","serial":"F31ADEAD","part":"CBD48S40BS8MA-16","size_bytes":17179869184}', 'report')`, []any{arrived}},
		{`INSERT INTO event (ts, kind, host_id, detail, source) VALUES (?, 'dimm_changed', 1, '{"change":"replaced","slot":"DIMM 0 (P0 CHANNEL A)","serial":"D55E2CF0","part":"F5-5600S4040A16G","from_serial":"F31ADEAD","from_part":"CBD48S40BS8MA-16"}', 'report')`, []any{replaced}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatalf("migrate = %v", err)
	}

	d, err := s.GetDIMM(ctx, "F31ADEAD")
	if err != nil {
		t.Fatalf("GetDIMM(replaced Kingston) = %v", err)
	}
	if d.Status != StatusSuspect || len(d.Places) != 1 {
		t.Fatalf("GetDIMM = %+v; want suspect, one place", d)
	}
	p := d.Places[0]
	if p.Hostname != "render2" || p.DIMM.Slot != "DIMM 0 (P0 CHANNEL A)" || p.DIMM.Part != "CBD48S40BS8MA-16" || p.DIMM.SizeBytes != 16<<30 || p.FirstSeen.Unix() != arrived || p.GoneAt.Unix() != replaced {
		t.Errorf("rebuilt place = %+v", p)
	}
	if _, err := s.AnnotateDIMM(ctx, "F31ADEAD", StatusBad, "pulled", "scott"); err != nil {
		t.Errorf("AnnotateDIMM(replaced Kingston) = %v", err)
	}

	rows, err := s.ListDIMMs(ctx, "", false)
	if err != nil || len(rows) != 1 || rows[0].DIMM.Serial != "D55E2CF0" || rows[0].Status != StatusShelved || rows[0].CEDay != 3 || rows[0].DIMM.CE != 3 {
		t.Errorf("ListDIMMs = %+v, %v; want the G.Skill, shelved, 3 CE today", rows, err)
	}
	var key, reason string
	if err := db.QueryRow(`SELECT m.key, p.end_reason FROM dimm_placement p JOIN dimm_module m USING (module_id) WHERE m.part = 'CMSX16'`).Scan(&key, &reason); err != nil || key != "slot:1:DIMM 1|CMSX16" || reason != "vanished" {
		t.Errorf("placeholder module = %q, %q, %v; want keyed by slot, vanished", key, reason, err)
	}
	for _, gone := range []string{"dimm", "dimm_status"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, gone).Scan(&n); err != nil || n != 0 {
			t.Errorf("table %s still there", gone)
		}
	}
}

// TestDIMMIdentifiableMatchesMigration: the SQL test migration 020 uses
// to key modules agrees with DIMMIdentifiable.
func TestDIMMIdentifiableMatchesMigration(t *testing.T) {
	body, err := migrationFS.ReadFile("migrations/020_dimm_module.sql")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	start := strings.Index(src, "SELECT serial, NOT (")
	end := strings.Index(src, "AS ok\n")
	if start < 0 || end < 0 {
		t.Fatal("can't find the identifiability test in migration 020")
	}
	expr := src[start+len("SELECT serial, ") : end]
	h := newHarness(t)
	for _, serial := range []string{"F41B398A", "80CE042542F50C0000", "0x0000ABCD", "0", "0x0", "0x", "00000000", "0x00000000", "FFFFFFFF", "0xffff", "ff0f",
		"", "   ", "SerNum0", "SerNum12", "SerNumX", "Unknown", "Not Specified", "NONE", "N/A", "na", "NO DIMM", "To Be Filled By O.E.M.", " 1234 "} {
		var ok bool
		q := `SELECT ` + expr + ` FROM (SELECT ? AS serial, t, CASE WHEN lower(substr(t, 1, 2)) = '0x' THEN substr(t, 3) ELSE t END AS u FROM (SELECT trim(?) AS t))`
		if err := h.s.db.QueryRow(q, serial, serial).Scan(&ok); err != nil {
			t.Fatalf("%q: %v", serial, err)
		}
		if want := DIMMIdentifiable(serial); ok != want {
			t.Errorf("migration says %q identifiable = %v, DIMMIdentifiable says %v", serial, ok, want)
		}
	}
}

// TestDIMMSharedSerials: modules that one report shows with the same part
// and serial in several slots (soldered LPDDR, every package 20000000)
// are told apart by slot, each with its own size; the same serial on
// another host is another set of modules again.
func TestDIMMSharedSerials(t *testing.T) {
	h := newHarness(t)
	lpddr := func(slot string, size uint64) DIMM {
		return DIMM{Slot: slot, SizeBytes: size, Type: "LPDDR5", Manufacturer: "Micron Technology", Serial: "20000000"}
	}
	h.submit(Report{Host: hostA, ObservedAt: h.now, Devices: []ReportDevice{devX}, Complete: true,
		DIMMs: []DIMM{lpddr("Controller0-ChannelA", 3<<30), lpddr("Controller0-ChannelB", 3<<30)}})
	h.submit(Report{Host: hostB, ObservedAt: h.now, Devices: []ReportDevice{devY}, Complete: true,
		DIMMs: []DIMM{lpddr("Controller0-ChannelA", 4<<30), lpddr("Controller0-ChannelB", 4<<30)}})
	if n := h.count(`SELECT COUNT(*) FROM dimm_module`); n != 4 {
		t.Errorf("modules = %d, want 4: one per host and slot", n)
	}
	sums, err := h.s.MemorySummaries(h.ctx, "storage1")
	if err != nil || len(sums) != 1 || sums[0].FirmwareBytes != 6<<30 {
		t.Errorf("storage1 summary = %+v, %v; want 6 GiB by firmware", sums, err)
	}
	if _, err := h.s.ResolveDIMM(h.ctx, "20000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ResolveDIMM(shared serial) = %v, want not found", err)
	}
	if _, err := h.s.ResolveDIMM(h.ctx, "storage1:Controller0-ChannelA"); !errors.Is(err, ErrNoSerial) || !strings.Contains(err.Error(), "other modules on storage1 report the same part and serial") {
		t.Errorf("ResolveDIMM(storage1:Controller0-ChannelA) = %v, want ErrNoSerial saying the serial is shared", err)
	}
}

// TestDIMMSharedSerialMigration: migration 021 splits a module 020 keyed
// by a serial several slots of one host share into one per slot, and
// leaves a module open on two hosts (one that moved) alone.
func TestDIMMSharedSerialMigration(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	s := &Store{db: db, now: func() time.Time { return now }}
	ctx := context.Background()
	if err := s.migrateTo(ctx, 20); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO host (host_id, machine_id, hostname, first_seen) VALUES (1, 'aaaa', 'r3', 0), (2, 'bbbb', 'web1', 0), (3, 'cccc', 'render2', 0)`,
		`INSERT INTO dimm_module (module_id, key, serial, size_bytes, type, first_seen, last_seen) VALUES (1, '|20000000', '20000000', 4294967296, 'LPDDR5', 0, 0)`,
		`INSERT INTO dimm_placement (module_id, host_id, key, slot, first_seen, last_seen) VALUES (1, 1, 'ChannelA', 'ChannelA', 0, 0), (1, 1, 'ChannelB', 'ChannelB', 0, 0)`,
		`INSERT INTO dimm_placement (module_id, host_id, key, slot, first_seen, last_seen, ended_at, end_reason) VALUES (1, 1, 'ChannelC', 'ChannelC', 0, 0, 0, 'vanished')`,
		`INSERT INTO dimm_module (module_id, key, part, serial, size_bytes, status, first_seen, last_seen) VALUES (2, 'CT32G56C46S5.M16D1|E9428D8F', 'CT32G56C46S5.M16D1', 'E9428D8F', 34359738368, 'suspect', 0, 0)`,
		`INSERT INTO dimm_placement (module_id, host_id, key, slot, first_seen, last_seen) VALUES (2, 2, 'DIMM0', 'DIMM0', 0, 0), (2, 3, 'DIMM 0', 'DIMM 0', 0, 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatalf("migrate = %v", err)
	}
	rows, err := db.Query(`SELECT m.key FROM dimm_placement p JOIN dimm_module m USING (module_id) WHERE p.host_id = 1 ORDER BY p.key`)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	if got, want := strings.Join(keys, " "), "slot:1:ChannelA| slot:1:ChannelB| slot:1:ChannelC|"; got != want {
		t.Errorf("r3's modules = %q, want %q", got, want)
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM dimm_module WHERE key = '|20000000'`).Scan(&n)
	if n != 0 {
		t.Errorf("the merged module is still there")
	}
	if d, err := s.GetDIMM(ctx, "E9428D8F"); err != nil || len(d.Places) != 2 || d.Status != StatusSuspect {
		t.Errorf("moved module = %+v, %v; want left alone, two places, still suspect", d, err)
	}
}
