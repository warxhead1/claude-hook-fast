package buildtrace

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const gib = 1024 * mib

type fakeProcs struct {
	avail int64
	rss   map[int]int64 // a pid is alive when it has an entry
}

func (f *fakeProcs) available() (int64, error) { return f.avail, nil }
func (f *fakeProcs) start(pid int) uint64 {
	if _, ok := f.rss[pid]; ok {
		return uint64(pid)
	}
	return 0
}
func (f *fakeProcs) treeRSS(roots []int) map[int]int64 {
	out := map[int]int64{}
	for _, r := range roots {
		out[r] = f.rss[r]
	}
	return out
}

// testGate runs on a fake clock that only sleeping advances.
func testGate(t *testing.T, f *fakeProcs, pid int) (*gate, *[]string) {
	t.Helper()
	now := time.Unix(1000, 0)
	said := &[]string{}
	cfg := admitConfig{dir: t.TempDir(), reserve: 4 * gib, maxWait: 15 * time.Minute,
		patience: 2 * time.Minute, gap: time.Minute, idle: 30 * time.Second, poll: 3 * time.Second, lockWait: time.Second}
	return &gate{cfg: cfg, view: f, pid: pid, beat: func() {},
		now:   func() time.Time { return now },
		sleep: func(d time.Duration) { now = now.Add(d) },
		say:   func(s string) { *said = append(*said, s) },
	}, said
}

func readState(t *testing.T, c admitConfig) (s admitState) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func hold(t *testing.T, g *gate, pid int, need int64) {
	t.Helper()
	other := *g
	other.pid = pid
	if err := other.reserve(need, "held"); err != nil {
		t.Fatal(err)
	}
}

func TestGateFits(t *testing.T) {
	g, said := testGate(t, &fakeProcs{avail: 10 * gib, rss: map[int]int64{100: 0}}, 100)
	r, err := g.wait(6*gib, "python:a.py")
	if err != nil || r.Outcome != "fits" || r.WaitS != 0 || len(*said) != 0 {
		t.Fatalf("got %+v %v %v", r, err, *said)
	}
	if s := readState(t, g.cfg); len(s.Running) != 1 || s.Running[0].Need != 6*gib || len(s.Queue) != 0 {
		t.Fatalf("state %+v", s)
	}
}

// The untouched part of a reservation is not free; the touched part already
// left MemAvailable. It waits, says so once, and starts when the holder ends.
func TestGateWaitsForReservedMemory(t *testing.T) {
	f := &fakeProcs{avail: 11 * gib, rss: map[int]int64{100: 0, 200: 1 * gib}}
	g, said := testGate(t, f, 100)
	hold(t, g, 200, 5*gib) // 4 GiB untouched: 11-4-4 = 3 free
	sleep := g.sleep
	n := 0
	g.sleep = func(d time.Duration) {
		if sleep(d); func() bool { n++; return n == 3 }() {
			delete(f.rss, 200) // the holder died without releasing
		}
	}
	r, err := g.wait(4*gib, "python:a.py")
	if err != nil || r.Outcome != "waited" || r.WaitS != 9 {
		t.Fatalf("got %+v %v", r, err)
	}
	if len(*said) != 1 || !strings.Contains((*said)[0], "3.0 GB free (1 running, reserve 4.0 GB), place 1 of 1") {
		t.Fatalf("said %q", *said)
	}
	if s := readState(t, g.cfg); len(s.Running) != 1 || s.Running[0].Pid != 100 {
		t.Fatalf("the dead holder must be gone: %+v", s)
	}
}

// A page script that closed its browser keeps its process for hours. It books
// neither memory nor a place then, and it counts again once it has grown.
func TestIdleHolderCountsForNothing(t *testing.T) {
	now := time.Unix(10_000, 0)
	holder := func(age time.Duration) ticket {
		return ticket{Pid: 200, Start: 200, Need: 4 * gib, Kind: "browser", Since: now.Add(-age).UnixMilli()}
	}
	c := admitConfig{jobs: 1, reserve: 4 * gib, patience: 2 * time.Minute}
	for _, tc := range []struct {
		name string
		age  time.Duration
		rss  int64
		ok   bool
	}{
		{"just started", time.Minute, 50 * mib, false},
		{"idle for an hour", time.Hour, 50 * mib, true},
		{"old and still at work", time.Hour, gib, false},
	} {
		s := &admitState{Running: []ticket{holder(tc.age), {Pid: 300, Start: 300, Need: gib, Kind: "browser", Since: now.UnixMilli()}},
			Queue: []ticket{{Pid: 100, Start: 100, Need: 3 * gib, Since: now.UnixMilli(), Seen: now.UnixMilli()}}}
		f := &fakeProcs{rss: map[int]int64{100: 0, 200: tc.rss, 300: gib}}
		if d := decide(s, 100, 8*gib, f, now, c); d.ok != tc.ok {
			t.Errorf("%s: %+v", tc.name, d)
		}
	}
}

// With every place taken but memory to spare, the first in line waits for patience
// and no longer. Without the memory it goes on waiting.
func TestFullLineLetsTheFirstPass(t *testing.T) {
	for _, tc := range []struct {
		avail   int64
		outcome string
		waited  float64
	}{{20 * gib, "full", 120}, {6 * gib, "timeout", 900}} {
		f := &fakeProcs{avail: tc.avail, rss: map[int]int64{100: 0, 200: gib, 201: gib, 202: gib}}
		g, _ := testGate(t, f, 100)
		g.cfg.jobs = 2
		for pid := 200; pid <= 202; pid++ {
			hold(t, g, pid, gib)
		}
		if r, err := g.wait(3*gib, "python:a.py"); err != nil || r.Outcome != tc.outcome || r.WaitS != tc.waited {
			t.Errorf("%d GiB free: %+v %v", tc.avail/gib, r, err)
		}
	}
}

func TestGateTimeoutStartsAnyway(t *testing.T) {
	g, said := testGate(t, &fakeProcs{avail: 1 * gib, rss: map[int]int64{100: 0, 200: 0}}, 100)
	hold(t, g, 200, gib)
	r, err := g.wait(3*gib, "v")
	if err != nil || r.Outcome != "timeout" || r.WaitS != 900 || len(*said) != 1 {
		t.Fatalf("got %+v %v %d lines", r, err, len(*said))
	}
	if s := readState(t, g.cfg); len(s.Running) != 2 || len(s.Queue) != 0 || s.Forced == nil || s.Forced.Pid != 100 {
		t.Fatalf("a timed-out job is counted as running: %+v", s)
	}
}

// The next forced start waits for the last one to reach its peak, or for gap.
func TestForcedStartsSettle(t *testing.T) {
	now := time.Unix(1000, 0)
	last := &ticket{Pid: 7, Need: 3 * gib, Since: now.UnixMilli()}
	for name, tc := range map[string]struct {
		rss   int64
		after time.Duration
		want  bool
	}{"still growing": {2 * gib, 59 * time.Second, false}, "at its peak": {3 * gib, time.Second, true},
		"gap passed": {0, time.Minute, true}} {
		if got := forcedSettled(last, map[int]int64{7: tc.rss}, now.Add(tc.after), time.Minute); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A small job passes a large waiter until the large one has waited past
// patience; from then on its memory is held for it.
func TestQueueOrder(t *testing.T) {
	now := time.Unix(10000, 0)
	f := &fakeProcs{rss: map[int]int64{1: 0, 2: 0, 3: 0}}
	c := admitConfig{patience: 2 * time.Minute}
	queued := func(age time.Duration, needs ...int64) *admitState {
		s := &admitState{}
		for i, n := range needs {
			s.Queue = append(s.Queue, ticket{Pid: i + 1, Need: n, Since: now.Add(-age).UnixMilli(), Seen: now.UnixMilli()})
		}
		return s
	}
	for name, tc := range map[string]struct {
		s     *admitState
		me    int
		avail int64
		ok    bool
	}{
		"small passes a large waiter":       {queued(time.Minute, 8*gib, 2*gib), 2, 4 * gib, true},
		"large waiter past patience holds":  {queued(3*time.Minute, 8*gib, 2*gib), 2, 9 * gib, false},
		"small fits beside the held memory": {queued(3*time.Minute, 8*gib, 2*gib), 2, 10 * gib, true},
		"an earlier job that fits is first": {queued(time.Second, 3*gib, 3*gib), 2, 4 * gib, false},
		"the head itself starts":            {queued(time.Second, 3*gib, 3*gib), 1, 4 * gib, true},
	} {
		if got := decide(tc.s, tc.me, tc.avail, f, now, c); got.ok != tc.ok || got.place != tc.me {
			t.Errorf("%s: %+v", name, got)
		}
	}
	frozen := queued(3*time.Minute, 8*gib, 2*gib)
	frozen.Queue[0].Seen = now.Add(-2 * time.Minute).UnixMilli()
	if !decide(frozen, 2, 4*gib, f, now, c).ok {
		t.Error("a waiter that stopped polling must not hold memory")
	}
}

func TestLimitCapsAdmittedTotal(t *testing.T) {
	g, _ := testGate(t, &fakeProcs{avail: 60 * gib, rss: map[int]int64{100: 0, 200: 3 * gib}}, 100)
	g.cfg.limit, g.cfg.maxWait = 5*gib, 6*time.Second
	hold(t, g, 200, 2*gib) // it grew past its prediction: 3 GiB count
	r, err := g.wait(3*gib, "v")
	if err != nil || r.Outcome != "timeout" {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestBrokenStateFileFailsOpenOnce(t *testing.T) {
	g, _ := testGate(t, &fakeProcs{avail: 10 * gib, rss: map[int]int64{100: 0}}, 100)
	path := filepath.Join(g.cfg.dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"running":[`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.wait(3*gib, "v"); err == nil || !strings.Contains(err.Error(), "broken state") {
		t.Fatalf("want a broken state error, got %v", err)
	}
	if r, err := g.wait(3*gib, "v"); err != nil || r.Outcome != "fits" {
		t.Fatalf("the next job starts clean: %+v %v", r, err)
	}
}

func TestLockHeldTooLongFailsOpen(t *testing.T) {
	g, _ := testGate(t, &fakeProcs{avail: 10 * gib, rss: map[int]int64{100: 0}}, 100)
	g.cfg.lockWait = 30 * time.Millisecond
	other, err := os.OpenFile(filepath.Join(g.cfg.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := g.wait(3*gib, "v"); err == nil || !strings.Contains(err.Error(), "state lock") {
		t.Fatalf("want a lock error, got %v", err)
	}
}

func TestWatchRecoversPanicAndHang(t *testing.T) {
	r, held := watch(time.Second, func(func()) (AdmitRecord, bool) { panic("boom") })
	if r.Outcome != "fault" || r.Fault != "boom" || held {
		t.Fatalf("panic: %+v", r)
	}
	stuck := make(chan struct{})
	defer close(stuck)
	r, _ = watch(50*time.Millisecond, func(func()) (AdmitRecord, bool) { <-stuck; return AdmitRecord{}, true })
	if r.Outcome != "fault" || r.Fault != "gate hung" {
		t.Fatalf("hang: %+v", r)
	}
}

func TestHeadlessBlenderOnly(t *testing.T) {
	for _, tc := range []struct {
		real string
		args string
		want bool
	}{
		{"/usr/bin/blender", "-b x.blend", true},
		{"/opt/blender-lts", "--factory-startup --background", true},
		{"/usr/bin/blender", "x.blend", false},
		{"/usr/bin/blender", "--python a.py -- -b", false},
		{"/usr/bin/python3", "-b a.py", false},
	} {
		if got := headlessBlender(tc.real, strings.Fields(tc.args)); got != tc.want {
			t.Errorf("%s %s: %v", tc.real, tc.args, got)
		}
	}
}

func spoolWith(t testing.TB, dir, day string, recs ...Record) {
	t.Helper()
	var b bytes.Buffer
	for i, r := range recs {
		r.V, r.ID = 1, strconv.Itoa(i)
		line, _ := json.Marshal(r)
		b.Write(append(line, '\n'))
	}
	if err := os.WriteFile(filepath.Join(dir, "runs-"+day+".jsonl"), b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func run(verb, repo string, gbPeak float64, exit int) Record {
	return Record{Tool: "blender", Verb: verb, Git: &GitID{Repo: repo}, MaxRSSKB: int64(gbPeak * 1048576), Exit: exit}
}

func TestPredictPeak(t *testing.T) {
	dir := t.TempDir()
	spoolWith(t, dir, "2026-01-01", run("python:old.py", "game", 2, 0), run("python:a.py", "game", 7, 0))
	recent := []Record{run("python:a.py", "game", 8, 0)} // older than the last ten
	for range historyRuns {
		recent = append(recent, run("python:a.py", "game", 3, 0))
	}
	recent = append(recent, run("python:a.py", "other", 9, 0), run("python:crash.py", "game", 0.1, 1),
		run("python:small.py", "game", 0.5, 0))
	// Enough filler that the wanted lines span several read chunks.
	for range 2000 {
		recent = append(recent, run("python:filler.py", strings.Repeat("x", 300), 1, 0))
	}
	spoolWith(t, dir, "2026-01-02", recent...)
	for verb, want := range map[string]float64{"python:a.py": 3, "python:old.py": 2, "python:small.py": 0.5,
		"python:crash.py": 0, "python:new.py": 0} {
		got, known := predictPeak(dir, verb, "game")
		if got != int64(want*float64(gib)) || known != (want > 0) {
			t.Errorf("%s: %d known=%v", verb, got, known)
		}
	}
}

// shimBlender runs the shim as `blender` over a fake one, on a test spool where
// no job can ever fit (a 1 MiB cap), so every gated run waits or faults.
type shimBlender struct {
	root, shim, path string
}

func newShimBlender(t *testing.T) shimBlender {
	t.Helper()
	self, _ := os.Executable()
	root, shims, real := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(self, filepath.Join(shims, "blender")); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\necho ran \"$BUILDTRACE_ADMITTED\"\n"
	if err := os.WriteFile(filepath.Join(real, "blender"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "spool"), 0o755); err != nil {
		t.Fatal(err)
	}
	return shimBlender{root: root, shim: filepath.Join(shims, "blender"), path: shims + ":" + real + ":/usr/bin:/bin"}
}

func (s shimBlender) cmd(env ...string) *exec.Cmd {
	c := exec.Command(s.shim, "-b")
	c.Env = append(append(os.Environ(), "BT_HELPER=1", "BT_AS_SHIM=1", "PATH="+s.path,
		"BUILDTRACE_SPOOL="+filepath.Join(s.root, "spool"), "BUILDTRACE_RUN=", "BUILDTRACE_OFF=",
		admittedEnv+"=", forgeAdmittedEnv+"=", "BUILDTRACE_ADMIT_OFF=", "BUILDTRACE_ADMIT_LIMIT_MB=1",
		"BUILDTRACE_ADMIT_MAX_WAIT=300ms", "BUILDTRACE_ADMIT_POLL=50ms"), env...)
	return c
}

func (s shimBlender) last(t *testing.T) *AdmitRecord {
	t.Helper()
	recs := spoolRecords(t, filepath.Join(s.root, "spool"))
	if len(recs) == 0 {
		t.Fatal("no record")
	}
	return recs[len(recs)-1].Admit
}

func TestShimGate(t *testing.T) {
	me := strconv.Itoa(os.Getpid())
	for name, tc := range map[string]struct {
		env     []string
		setup   func(s shimBlender)
		outcome string // "" means the gate did not apply
		waits   bool
	}{
		"unknown job waits then starts": {outcome: "timeout", waits: true},
		"nested under this gate":        {env: []string{admittedEnv + "=" + me}},
		"under the forge":               {env: []string{forgeAdmittedEnv + "=" + me}, outcome: "forge"},
		"stale forge holder":            {env: []string{forgeAdmittedEnv + "=999999999"}, outcome: "timeout", waits: true},
		"off by environment":            {env: []string{"BUILDTRACE_ADMIT_OFF=1"}},
		"off by file": {setup: func(s shimBlender) {
			_ = os.WriteFile(filepath.Join(s.root, "admit-off"), nil, 0o644)
		}},
		"panic in the gate": {env: []string{"BT_PANIC=admit"}, outcome: "fault"},
		"broken state file": {outcome: "fault", setup: func(s shimBlender) {
			_ = os.MkdirAll(filepath.Join(s.root, "admit"), 0o755)
			_ = os.WriteFile(filepath.Join(s.root, "admit", "state.json"), []byte("{{"), 0o644)
		}},
		"state dir is a file": {outcome: "fault", setup: func(s shimBlender) {
			_ = os.WriteFile(filepath.Join(s.root, "admit"), nil, 0o644)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShimBlender(t)
			if tc.setup != nil {
				tc.setup(s)
			}
			var stderr bytes.Buffer
			c := s.cmd(tc.env...)
			c.Stderr = &stderr
			out, err := c.Output()
			if err != nil || !strings.HasPrefix(string(out), "ran") {
				t.Fatalf("the tool must run: %q %v %s", out, err, stderr.String())
			}
			if waited := strings.Count(stderr.String(), "waits for memory"); waited != map[bool]int{true: 1}[tc.waits] {
				t.Errorf("stderr %q", stderr.String())
			}
			a := s.last(t)
			if (a == nil) != (tc.outcome == "") || a != nil && a.Outcome != tc.outcome {
				t.Fatalf("record %+v", a)
			}
		})
	}
}

func TestShimStartsWithStderrClosed(t *testing.T) {
	s := newShimBlender(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	defer w.Close()
	c := s.cmd()
	c.Stderr = w
	out, err := c.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) || err != nil || !strings.HasPrefix(string(out), "ran") {
		t.Fatalf("a closed stderr must not stop the tool: %q %v", out, err)
	}
	if a := s.last(t); a == nil || a.Outcome != "timeout" {
		t.Fatalf("record %+v", a)
	}
}

func TestAdmissionSummary(t *testing.T) {
	var recs []Record
	for i, a := range []*AdmitRecord{nil, {Outcome: "fits"}, {Outcome: "waited", WaitS: 30}, {Outcome: "timeout", WaitS: 900}, {Outcome: "fault"}} {
		recs = append(recs, Record{ID: fmt.Sprint(i), Admit: a})
	}
	got := summarize(recs, time.Now(), time.Now(), 0).Admission
	want := AdmissionSummary{Gated: 4, Waited: 2, WaitS: 930, MaxWaitS: 900, Timeouts: 1, Faults: 1}
	if got != want {
		t.Fatalf("got %+v", got)
	}
}

func TestLendScripts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BUILDTRACE_SPOOL", filepath.Join(root, "spool"))
	const name = "BLENDER_SYSTEM_SCRIPTS"
	headless := []string{"-b", "--factory-startup", "-P", "x.py"}
	try := func(had string, args []string) string {
		t.Setenv(name, had)
		lendScripts("/usr/bin/blender", args)
		return os.Getenv(name)
	}
	if got := try("", headless); got != "" {
		t.Fatalf("no folder, but %s=%q", name, got)
	}
	dir := filepath.Join(root, "blender-scripts")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, _ = filepath.EvalSymlinks(dir)
	if got := try("", headless); got != dir {
		t.Fatalf("headless Blender got %q, want %q", got, dir)
	}
	if got := try("/mine", headless); got != "/mine:"+dir {
		t.Fatalf("a caller's own folder was lost: %q", got)
	}
	if got := try("", []string{"scene.blend"}); got != "" {
		t.Fatalf("a Blender with a window got %q", got)
	}
}
