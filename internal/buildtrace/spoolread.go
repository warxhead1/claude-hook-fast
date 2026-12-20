package buildtrace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// spoolFiles lists runs-*.jsonl in date order.
func spoolFiles(dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "runs-*.jsonl"))
	sort.Strings(m)
	return m
}

// fileDate parses the UTC day from runs-YYYY-MM-DD.jsonl.
func fileDate(path string) (time.Time, bool) {
	b := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "runs-"), ".jsonl")
	t, err := time.Parse("2006-01-02", b)
	return t, err == nil
}

// readLines parses complete lines from offset on. It returns the records, the
// offset just past each one, and the offset past the last complete line; a torn
// final line waits for the next read. Malformed lines are skipped.
func readLines(path string, offset int64) ([]Record, []int64, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, offset, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, nil, offset, err
	}
	var recs []Record
	var ends []int64
	r := bufio.NewReaderSize(f, 1<<16)
	pos := offset
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // EOF: a partial line is left for next time
			break
		}
		pos += int64(len(line))
		var rec Record
		if json.Unmarshal(bytes.TrimSpace(line), &rec) == nil && rec.ID != "" {
			recs = append(recs, rec)
			ends = append(ends, pos)
		}
	}
	return recs, ends, pos, nil
}

// readSince loads every record that started at or after `since`.
func readSince(dir string, since time.Time) []Record {
	var out []Record
	day := since.UTC().Truncate(24 * time.Hour)
	for _, p := range spoolFiles(dir) {
		if d, ok := fileDate(p); ok && d.Before(day) {
			continue
		}
		recs, _, _, _ := readLines(p, 0)
		for _, r := range recs {
			if t, err := time.Parse(time.RFC3339Nano, r.Start); err == nil && !t.Before(since) {
				out = append(out, r)
			}
		}
	}
	return out
}

// CargoPoolEvent is one decision line from cargo-pool's events.jsonl.
type CargoPoolEvent struct {
	Event   string `json:"event"`
	Reason  string `json:"reason,omitempty"`
	Slot    string `json:"slot,omitempty"`
	Project string `json:"project,omitempty"`
	Verb    string `json:"verb,omitempty"`
	TS      string `json:"ts"`
	Pid     int    `json:"pid"`
}

func cargoPoolLog() string {
	if p := os.Getenv("BUILDTRACE_CARGO_POOL_LOG"); p != "" {
		return p
	}
	return filepath.Join(os.Getenv("HOME"), "data2", "cargo-build", "events.jsonl")
}

// loadPoolEvents reads the tail of cargo-pool's log (the last 4 MB is days of builds).
func loadPoolEvents(path string) []CargoPoolEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 4<<20 {
		_, _ = f.Seek(st.Size()-4<<20, io.SeekStart)
	}
	var out []CargoPoolEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		var e CargoPoolEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Pid > 0 {
			out = append(out, e)
		}
	}
	return out
}

func parsePoolTS(s string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// joinCargoPool attaches the pool decision to each cargo run. cargo-pool logs
// its own pid, which is the traced pid when cargo-pool execs buildtrace, and
// the decision is logged within seconds of the start.
func joinCargoPool(recs []Record, events []CargoPoolEvent) {
	byPid := map[int][]CargoPoolEvent{}
	for _, e := range events {
		byPid[e.Pid] = append(byPid[e.Pid], e)
	}
	for i := range recs {
		r := &recs[i]
		if r.Tool != "cargo" {
			continue
		}
		start, err := time.Parse(time.RFC3339Nano, r.Start)
		if err != nil {
			continue
		}
		for _, e := range byPid[r.Pid] {
			t, ok := parsePoolTS(e.TS)
			if !ok || t.Sub(start) > 30*time.Second || start.Sub(t) > 30*time.Second {
				continue
			}
			e := e
			if r.Cache == nil {
				r.Cache = &Cache{}
			}
			r.Cache.CargoPool = &e
			break
		}
	}
}

// markSccacheOverlap flags sccache deltas that ran alongside another cargo run.
func markSccacheOverlap(recs []Record) {
	type span struct{ a, b time.Time }
	spans := make([]span, len(recs))
	for i, r := range recs {
		t, _ := time.Parse(time.RFC3339Nano, r.Start)
		spans[i] = span{t, t.Add(time.Duration(r.WallS * float64(time.Second)))}
	}
	for i := range recs {
		if recs[i].Cache == nil || recs[i].Cache.Sccache == nil {
			continue
		}
		for j := range recs {
			if i != j && recs[j].Tool == "cargo" && spans[j].a.Before(spans[i].b) && spans[i].a.Before(spans[j].b) {
				recs[i].Cache.Sccache.Overlap = true
				break
			}
		}
	}
}

// fillTrees adds HEAD's tree hash, one `git cat-file --batch-check` per repo.
func fillTrees(recs []Record) {
	want := map[string]map[string]bool{}
	for _, r := range recs {
		if r.Git != nil && len(r.Git.Head) == 40 {
			if want[r.Git.CommonDir] == nil {
				want[r.Git.CommonDir] = map[string]bool{}
			}
			want[r.Git.CommonDir][r.Git.Head] = true
		}
	}
	trees := map[string]string{}
	for dir, shas := range want {
		var in bytes.Buffer
		order := make([]string, 0, len(shas))
		for s := range shas {
			order = append(order, s)
			in.WriteString(s + "^{tree}\n")
		}
		cmd := exec.Command("git", "--git-dir="+dir, "cat-file", "--batch-check=%(objectname) %(objecttype)")
		cmd.Stdin = &in
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		for i, l := range lines {
			if i < len(order) && strings.HasSuffix(l, " tree") {
				trees[dir+"\x00"+order[i]] = strings.Fields(l)[0]
			}
		}
	}
	for i := range recs {
		if g := recs[i].Git; g != nil {
			if t, ok := trees[g.CommonDir+"\x00"+g.Head]; ok {
				g.Tree = t
			}
		}
	}
}

func enrich(recs []Record) {
	fillTrees(recs)
	joinCargoPool(recs, loadPoolEvents(cargoPoolLog()))
	markSccacheOverlap(recs)
}
