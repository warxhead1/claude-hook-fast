package buildtrace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func writeSpool(t *testing.T, dir string, day time.Time, recs []Record, tail string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := spoolFile(dir, day)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range recs {
		b, _ := json.Marshal(r)
		f.Write(append(b, '\n'))
	}
	f.WriteString(tail)
	return path
}

func mkRecs(n, from int) []Record {
	out := make([]Record, n)
	for i := range out {
		out[i] = Record{V: 1, ID: fmt.Sprintf("id%05d", from+i), Tool: "go", Verb: "test",
			Start: fixedNow.Add(-time.Hour).Format(time.RFC3339Nano), WallS: 1, UserS: 2, Who: Who{Label: "claude:x"}}
	}
	return out
}

type sink struct {
	batches map[string][][]string
	failAt  int // fail the n-th run-channel batch (1-based); 0 never
	calls   int
}

func (s *sink) publish(channel string, lines [][]byte) error {
	if channel == RunChannel {
		s.calls++
		if s.calls == s.failAt {
			return errors.New("bus down")
		}
	}
	var ids []string
	for _, l := range lines {
		var r map[string]any
		if err := json.Unmarshal(l, &r); err != nil {
			return err
		}
		if id, ok := r["id"].(string); ok {
			ids = append(ids, id)
		} else {
			ids = append(ids, "summary")
		}
	}
	if s.batches == nil {
		s.batches = map[string][][]string{}
	}
	s.batches[channel] = append(s.batches[channel], ids)
	return nil
}

func (s *sink) runIDs() []string {
	var all []string
	for _, b := range s.batches[RunChannel] {
		all = append(all, b...)
	}
	return all
}

func newPub(dir string, s *sink) *Publisher {
	return &Publisher{Spool: dir, Now: func() time.Time { return fixedNow }, Publish: s.publish}
}

func TestPublisherBatchesAndNeverRepeats(t *testing.T) {
	t.Setenv("BUILDTRACE_CARGO_POOL_LOG", filepath.Join(t.TempDir(), "none"))
	dir := filepath.Join(t.TempDir(), "spool")
	path := writeSpool(t, dir, fixedNow, mkRecs(450, 0), "")
	s := &sink{}
	res := newPub(dir, s).Run()
	if res.Error != "" || res.Published != 450 || res.Batches != 3 || !res.Summary {
		t.Fatalf("first run: %+v", res)
	}
	sizes := []int{}
	for _, b := range s.batches[RunChannel] {
		sizes = append(sizes, len(b))
	}
	if fmt.Sprint(sizes) != "[200 200 50]" {
		t.Fatalf("batch sizes %v", sizes)
	}
	// Nothing new: nothing published, and the summary waits for its interval.
	if res := newPub(dir, s).Run(); res.Published != 0 || res.Summary {
		t.Fatalf("idle rerun: %+v", res)
	}
	// New lines plus a torn last line: only the complete ones go out.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	for _, r := range mkRecs(5, 1000) {
		b, _ := json.Marshal(r)
		f.Write(append(b, '\n'))
	}
	torn, _ := json.Marshal(mkRecs(1, 2000)[0])
	f.Write(torn[:20])
	if res := newPub(dir, s).Run(); res.Published != 5 {
		t.Fatalf("append run: %+v", res)
	}
	f.Write(append(torn[20:], '\n'))
	f.Close()
	if res := newPub(dir, s).Run(); res.Published != 1 {
		t.Fatalf("completed torn line: %+v", res)
	}
	ids := s.runIDs()
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("%s published twice", id)
		}
		seen[id] = true
	}
	if len(ids) != 456 {
		t.Fatalf("want 456 distinct ids, got %d", len(ids))
	}
}

func TestPublisherRetriesFailedBatchOnly(t *testing.T) {
	t.Setenv("BUILDTRACE_CARGO_POOL_LOG", filepath.Join(t.TempDir(), "none"))
	dir := filepath.Join(t.TempDir(), "spool")
	writeSpool(t, dir, fixedNow, mkRecs(450, 0), "{not json}\n")
	s := &sink{failAt: 2}
	if res := newPub(dir, s).Run(); res.Error == "" || res.Published != 200 {
		t.Fatalf("failing run: %+v", res)
	}
	if res := newPub(dir, s).Run(); res.Error != "" || res.Published != 250 {
		t.Fatalf("retry run: %+v", res)
	}
	ids := s.runIDs()
	if len(ids) != 450 || ids[200] != "id00200" || ids[449] != "id00449" {
		t.Fatalf("want each id once in order, got %d ids", len(ids))
	}
}

func TestPublisherKeepsUnpublishedOldFiles(t *testing.T) {
	t.Setenv("BUILDTRACE_CARGO_POOL_LOG", filepath.Join(t.TempDir(), "none"))
	dir := filepath.Join(t.TempDir(), "spool")
	old := fixedNow.AddDate(0, 0, -(retainDays + 5))
	oldPath := writeSpool(t, dir, old, mkRecs(3, 0), "")
	s := &sink{failAt: 1}
	newPub(dir, s).Run()
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal("an unpublished file must survive retention")
	}
	if res := newPub(dir, s).Run(); res.Removed != 1 || res.Published != 3 {
		t.Fatalf("published then pruned: %+v", res)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatal("published file past retention should be removed")
	}
}

func TestNervousBatchFake(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "nervous")
	script := `#!/bin/sh
[ "$1" = publish-batch ] || exit 9
n=$(grep -c .)
[ -f "` + dir + `/fail" ] && { echo '{"published":0,"rejected":[]}'; exit 1; }
printf '{"published":%s,"rejected":[]}\n' "$n"
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := [][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`)}
	if err := nervousBatch(fake, RunChannel, lines); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "fail"), nil, 0o644)
	if err := nervousBatch(fake, RunChannel, lines); err == nil {
		t.Fatal("a failed publish-batch must be an error so the cursor stays")
	}
}

func TestJoinCargoPoolAndSummary(t *testing.T) {
	start := fixedNow.Add(-10 * time.Minute)
	recs := []Record{
		{ID: "a", Tool: "cargo", Verb: "test", Pid: 41, Start: start.Format(time.RFC3339Nano), WallS: 90, UserS: 100, SysS: 10,
			Git: &GitID{Repo: "hearth", Toplevel: "/w/hearth-a"}, Who: Who{Label: "claude:1"},
			Cache: &Cache{Sccache: &SccacheDelta{Requests: 10, Hits: 6, Misses: 4}}},
		{ID: "b", Tool: "cargo", Verb: "build", Pid: 42, Start: start.Add(time.Minute).Format(time.RFC3339Nano), WallS: 5, UserS: 8,
			Git: &GitID{Repo: "hearth", Toplevel: "/w/hearth-b"}, Who: Who{Label: "claude:2"}, Exit: 101},
		{ID: "c", Parent: "a", Tool: "go", Verb: "test", Start: start.Format(time.RFC3339Nano), WallS: 2, UserS: 3,
			Git: &GitID{Repo: "hearth", Toplevel: "/w/hearth-a"}, Who: Who{Label: "claude:1"}},
	}
	mst := time.FixedZone("MST", -7*3600)
	events := []CargoPoolEvent{
		{Event: "hit", Slot: "pool-1", Pid: 41, TS: start.Add(time.Second).In(mst).Format("2006-01-02T15:04:05-0700")},
		{Event: "miss", Reason: "owner-switch", Slot: "pool-0", Pid: 42, TS: start.Add(time.Minute).In(mst).Format("2006-01-02T15:04:05-0700")},
		{Event: "hit", Pid: 41, TS: start.Add(-time.Hour).In(mst).Format("2006-01-02T15:04:05-0700")}, // pid reuse, too old
	}
	joinCargoPool(recs, events)
	if recs[0].Cache.CargoPool == nil || recs[0].Cache.CargoPool.Slot != "pool-1" || recs[1].Cache.CargoPool.Reason != "owner-switch" {
		t.Fatalf("join: %+v %+v", recs[0].Cache, recs[1].Cache)
	}
	markSccacheOverlap(recs)
	if !recs[0].Cache.Sccache.Overlap {
		t.Fatal("run a overlaps cargo run b")
	}
	s := summarize(recs, fixedNow.Add(-time.Hour), fixedNow, 10)
	if s.Runs != 3 || s.TopLevel != 2 || s.CPUS != 118 || s.Fails != 1 {
		t.Fatalf("totals: %+v", s)
	}
	if len(s.ByRepo) != 1 || s.ByRepo[0].Key != "hearth" || len(s.ByRepo[0].Worktrees) != 2 || s.ByRepo[0].Worktrees[0].Key != "/w/hearth-a" {
		t.Fatalf("by repo: %+v", s.ByRepo)
	}
	if s.SlowestVerbs[0].Verb != "test" || s.SlowestVerbs[0].Tool != "cargo" {
		t.Fatalf("slowest: %+v", s.SlowestVerbs)
	}
	if *s.Cache.PoolRate != 0.5 || *s.Cache.SccRate != 0.6 || s.Cache.Reasons["owner-switch"] != 1 {
		t.Fatalf("cache: %+v", s.Cache)
	}
	if s.Who[0].Key != "claude:1" {
		t.Fatalf("who: %+v", s.Who)
	}
	scratch := []Record{
		{ID: "s1", Start: start.Format(time.RFC3339Nano), Git: &GitID{Repo: "c", Toplevel: "/home/e/tmp/pytest-of-e/pytest-4/t0/c"}},
		{ID: "s2", Start: start.Format(time.RFC3339Nano), Cwd: "/tmp/go-build1"},
	}
	if s2 := summarize(scratch, fixedNow.Add(-time.Hour), fixedNow, 10); len(s2.ByRepo) != 1 || s2.ByRepo[0].Key != "(test scratch)" {
		t.Fatalf("scratch repos: %+v", s2.ByRepo)
	}
	b, _ := json.Marshal(s)
	if len(b) > 16384 || !strings.Contains(string(b), `"top_level_runs":2`) {
		t.Fatalf("summary json %d bytes", len(b))
	}
}
