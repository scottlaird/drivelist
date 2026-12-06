package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// placeholderSerial matches serials firmware fills in when the module
// has none worth the name: all zeros or all Fs (with or without 0x),
// "SerNum0", and the usual not-a-value strings.
var placeholderSerial = regexp.MustCompile(`(?i)^(0x)?(0+|f+)$|^sernum\d*$|^(unknown|not specified|none|n/?a|no dimm|to be filled by o\.e\.m\.)$`)

// ErrNoSerial is the error for a module whose serial is blank or a
// placeholder: there is nothing to key a status on.
var ErrNoSerial = errors.New("no usable serial")

// DIMMIdentifiable reports whether a module's serial can tell it apart
// from others. A status is kept per part and serial, so a module with a
// blank or placeholder serial can't be given one.
func DIMMIdentifiable(serial string) bool {
	s := strings.TrimSpace(serial)
	return s != "" && !placeholderSerial.MatchString(s)
}

// DIMMRef names a memory module across slots and hosts.
type DIMMRef struct {
	Part, Serial string
	id           int64 // its dimm_module row
}

func (r DIMMRef) String() string { return strings.TrimSpace(r.Part + " " + r.Serial) }

// ResolveDIMM finds the module ref names. ref is a serial, an
// unambiguous prefix of one, PART/SERIAL, or HOST:SLOT for the module in
// that slot now (or last). Every module the server has seen counts,
// including ones since replaced or pulled. A module with a placeholder
// serial matches only by HOST:SLOT, and then fails: it can't be told
// apart from others, so nothing is kept about it as a module.
func (s *Store) ResolveDIMM(ctx context.Context, ref string) (DIMMRef, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return DIMMRef{}, fmt.Errorf("dimm %q: %w", ref, ErrNotFound)
	}
	if host, slot, ok := strings.Cut(ref, ":"); ok {
		return s.resolveDIMMSlot(ctx, ref, host, slot)
	}
	find := func(q string, args ...any) ([]DIMMRef, error) {
		rows, err := s.db.QueryContext(ctx, `SELECT module_id, part, serial FROM dimm_module WHERE key NOT LIKE 'slot:%' AND `+q+` ORDER BY serial, part`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []DIMMRef
		for rows.Next() {
			var r DIMMRef
			if err := rows.Scan(&r.id, &r.Part, &r.Serial); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}
	var tries [][]any
	if part, serial, ok := strings.Cut(ref, "/"); ok {
		tries = append(tries, []any{`part = ? COLLATE NOCASE AND serial = ? COLLATE NOCASE`, part, serial})
	}
	tries = append(tries, []any{`serial = ? COLLATE NOCASE`, ref}, []any{`serial LIKE ? || '%' COLLATE NOCASE`, ref})
	for _, try := range tries {
		found, err := find(try[0].(string), try[1:]...)
		if err != nil {
			return DIMMRef{}, err
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			return found[0], nil
		}
		var names []string
		for _, f := range found {
			names = append(names, f.Part+"/"+f.Serial)
		}
		return DIMMRef{}, &AmbiguousError{Ref: ref, Candidates: names}
	}
	return DIMMRef{}, fmt.Errorf("dimm %q: %w", ref, ErrNotFound)
}

// resolveDIMMSlot finds the module in a host's slot: the one there now,
// else the last one seen there. The slot matches exactly, ignoring case,
// or as an unambiguous prefix.
func (s *Store) resolveDIMMSlot(ctx context.Context, ref, hostRef, slot string) (DIMMRef, error) {
	h, err := s.ResolveHost(ctx, hostRef)
	if err != nil {
		return DIMMRef{}, err
	}
	slot = strings.TrimSpace(slot)
	type cand struct {
		key, moduleKey string
		DIMMRef
	}
	find := func(q string) ([]cand, error) {
		rows, err := s.db.QueryContext(ctx, `SELECT p.key, m.key, m.module_id, m.part, m.serial FROM `+dimmFrom+` WHERE p.host_id = ? AND `+q+` ORDER BY p.ended_at IS NULL DESC, p.last_seen DESC`, h.ID, slot)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []cand
		seen := map[string]bool{}
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.key, &c.moduleKey, &c.id, &c.Part, &c.Serial); err != nil {
				return nil, err
			}
			if !seen[c.key] {
				seen[c.key] = true
				out = append(out, c)
			}
		}
		return out, rows.Err()
	}
	for _, q := range []string{`p.key = ? COLLATE NOCASE`, `p.key LIKE ? || '%' COLLATE NOCASE`} {
		found, err := find(q)
		if err != nil {
			return DIMMRef{}, err
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			c := found[0]
			if strings.HasPrefix(c.moduleKey, "slot:") {
				if DIMMIdentifiable(c.Serial) {
					return DIMMRef{}, fmt.Errorf("the module in %s %s has %w: other modules on %s report the same part and serial (%q), so it can't be told apart from them", h.Hostname, c.key, ErrNoSerial, h.Hostname, c.Serial)
				}
				return DIMMRef{}, fmt.Errorf("the module in %s %s reports %w (%q), so it can't be told apart from others", h.Hostname, c.key, ErrNoSerial, c.Serial)
			}
			return c.DIMMRef, nil
		}
		var names []string
		for _, c := range found {
			names = append(names, h.Hostname+":"+c.key)
		}
		return DIMMRef{}, &AmbiguousError{Ref: ref, Candidates: names}
	}
	return DIMMRef{}, fmt.Errorf("dimm %q: no slot %q on %s: %w", ref, slot, h.Hostname, ErrNotFound)
}

// AnnotateDIMM records a status change or a note on a memory module, as
// Annotate does for drives. The event goes on the host the module was
// last seen on.
func (s *Store) AnnotateDIMM(ctx context.Context, ref, status, note, actor string) (Event, error) {
	if status != "" && !ValidStatus(status) {
		return Event{}, fmt.Errorf("status %q is not one of ok, suspect, bad, shelved, retired", status)
	}
	if status == "" && note == "" {
		return Event{}, errors.New("nothing to record: give a status or a note")
	}
	m, err := s.ResolveDIMM(ctx, ref)
	if err != nil {
		return Event{}, err
	}
	now := s.now()
	sqlTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer sqlTx.Rollback()
	t := &tx{Tx: sqlTx, ctx: ctx, now: now.Unix(), obs: now.Unix()}
	var hostID int64
	var key, previous string
	if err := t.QueryRowContext(ctx, `SELECT p.host_id, p.key, m.status FROM `+dimmFrom+` WHERE m.module_id = ? ORDER BY p.ended_at IS NULL DESC, p.last_seen DESC LIMIT 1`, m.id).Scan(&hostID, &key, &previous); err != nil {
		return Event{}, err
	}
	kind := EventDimmNote
	detail := map[string]any{"note": note, "part": m.Part, "serial": m.Serial, "slot": key}
	if status != "" {
		kind = EventDimmStatusChanged
		detail["status"], detail["previous"] = status, previous
		if _, err := t.ExecContext(ctx, `UPDATE dimm_module SET status = ? WHERE module_id = ?`, status, m.id); err != nil {
			return Event{}, err
		}
	}
	if err := t.event(kind, 0, hostID, detail, "user:"+actor, 0); err != nil {
		return Event{}, err
	}
	var id int64
	if err := t.QueryRowContext(ctx, `SELECT MAX(event_id) FROM event WHERE kind = ? AND host_id = ?`, kind, hostID).Scan(&id); err != nil {
		return Event{}, err
	}
	if err := sqlTx.Commit(); err != nil {
		return Event{}, err
	}
	evs, err := s.events(ctx, `WHERE e.event_id = ?`, id)
	if err != nil || len(evs) == 0 {
		return Event{}, errors.Join(err, ErrNotFound)
	}
	return evs[0], nil
}

// DIMMPlace is a slot a module has been seen in.
type DIMMPlace struct {
	Hostname  string
	DIMM      DIMM
	FirstSeen time.Time
	LastSeen  time.Time
	GoneAt    time.Time // zero while it is there
}

// DIMMDetail is one module: its status, every slot it has been seen in
// (newest first), and the events that name it.
type DIMMDetail struct {
	DIMMRef
	Status string
	Places []DIMMPlace
	Events []Event
}

// GetDIMM returns the module ref names; see ResolveDIMM.
func (s *Store) GetDIMM(ctx context.Context, ref string) (DIMMDetail, error) {
	m, err := s.ResolveDIMM(ctx, ref)
	if err != nil {
		return DIMMDetail{}, err
	}
	d := DIMMDetail{DIMMRef: m}
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM dimm_module WHERE module_id = ?`, m.id).Scan(&d.Status); err != nil {
		return DIMMDetail{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+dimmColumns+`, h.hostname FROM `+dimmFrom+` JOIN host h ON h.host_id = p.host_id WHERE m.module_id = ? ORDER BY p.ended_at IS NULL DESC, p.last_seen DESC`, m.id)
	if err != nil {
		return DIMMDetail{}, err
	}
	for rows.Next() {
		var p DIMMPlace
		r, err := scanDIMM(rows, &p.Hostname)
		if err != nil {
			rows.Close()
			return DIMMDetail{}, err
		}
		p.DIMM, p.FirstSeen, p.LastSeen, p.GoneAt = r.DIMM, time.Unix(r.firstSeen, 0).UTC(), time.Unix(r.lastSeen, 0).UTC(), unix(r.ended)
		d.Places = append(d.Places, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return DIMMDetail{}, err
	}
	// Events carry the module's serial in their detail: as "serial" when
	// it is the subject, as "from_serial" when it was replaced.
	quoted, _ := json.Marshal(m.Serial)
	if d.Events, err = s.events(ctx, `WHERE e.kind IN (?, ?, ?, ?, ?) AND (e.detail LIKE ? OR e.detail LIKE ?) ORDER BY e.ts DESC, e.event_id DESC LIMIT 200`,
		EventDimmChanged, EventMemoryErrors, EventHardwareError, EventDimmStatusChanged, EventDimmNote,
		`%"serial":`+string(quoted)+`%`, `%"from_serial":`+string(quoted)+`%`); err != nil {
		return DIMMDetail{}, err
	}
	return d, nil
}
