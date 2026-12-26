package buildtrace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDecideCountsHeavyJobs(t *testing.T) {
	now := time.Unix(1000, 0)
	tk := func(pid int, kind string, ago time.Duration) ticket {
		return ticket{Pid: pid, Start: uint64(pid), Need: 1 * gib, Kind: kind, Since: now.Add(-ago).UnixMilli(), Seen: now.UnixMilli()}
	}
	many := func(n int, kind string) (out []ticket) {
		for i := range n {
			out = append(out, tk(200+i, kind, time.Minute))
		}
		return out
	}
	big := tk(50, "", 0)
	big.Need = 60 * gib
	for name, tc := range map[string]struct {
		running, ahead []ticket
		ok, full       bool
	}{
		"a place is left":                        {running: many(5, "browser"), ok: true},
		"every place is taken":                   {running: many(6, "browser"), full: true},
		"builds take places too":                 {running: append(many(4, kindBuild), tk(300, "", 0), tk(301, "", 0)), full: true},
		"builds never shut the others out":       {running: append(many(9, kindBuild), tk(300, "", 0)), ok: true},
		"an earlier waiter goes first":           {running: many(5, "browser"), ahead: []ticket{tk(50, "", 0)}, full: true},
		"a waiter without memory holds no place": {running: many(5, "browser"), ahead: []ticket{big}, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeProcs{avail: 40 * gib, rss: map[int]int64{}}
			s := &admitState{Running: tc.running, Queue: append(tc.ahead, tk(100, "browser", 0))}
			for _, x := range tc.running {
				f.rss[x.Pid] = 1 * gib
			}
			c := admitConfig{reserve: 4 * gib, jobs: 6, patience: 2 * time.Minute}
			if v := decide(s, 100, f.avail, f, now, c); v.ok != tc.ok || v.full != tc.full {
				t.Fatalf("got ok=%v full=%v", v.ok, v.full)
			}
		})
	}
}

func sleeper(t *testing.T) int {
	t.Helper()
	c := exec.Command("sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	return c.Process.Pid
}

// The place belongs to the named process: a second call finds it, the next job
// waits for it at most maxWait, and a finished process gives it back.
func TestHoldFollowsTheProcess(t *testing.T) {
	root := t.TempDir()
	for k, v := range map[string]string{"BUILDTRACE_SPOOL": filepath.Join(root, "spool"), "BUILDTRACE_ADMIT_JOBS": "1",
		"BUILDTRACE_ADMIT_RESERVE_MB": "0", "BUILDTRACE_ADMIT_POLL": "20ms", admittedEnv: "", "GPU_LOCK": ""} {
		t.Setenv(k, v)
	}
	hold := func(pid int) AdmitRecord {
		return holdFor(linuxProcs{}, holdJob{pid: pid, tool: "browser", verb: "look.mjs", need: smallPeak, maxWait: 200 * time.Millisecond})
	}
	a, b, c, d := sleeper(t), sleeper(t), sleeper(t), sleeper(t)
	for _, step := range []struct {
		pid  int
		want string
	}{{a, "fits"}, {a, "held"}, {b, "fits"}, {c, "late"}} { // two places are always free for jobs that are no builds
		if r := hold(step.pid); r.Outcome != step.want {
			t.Fatalf("pid %d: want %s, got %+v", step.pid, step.want, r)
		}
	}
	if r := holdFor(linuxProcs{}, holdJob{pid: d, tool: "lab", verb: "scene", need: 400 * mib, maxWait: 200 * time.Millisecond}); r.Outcome != "small" {
		t.Fatalf("a small job starts at once in a full line: %+v", r)
	}
	for _, pid := range []int{a, b, c} {
		p, _ := os.FindProcess(pid)
		_ = p.Kill()
		_, _ = p.Wait()
	}
	if r := hold(d); r.Outcome != "fits" {
		t.Fatalf("the places of ended jobs are free: %+v", r)
	}
	if r := hold(a); r.Outcome != "fault" {
		t.Fatalf("a process that is gone gets no place: %+v", r)
	}
}

func TestBuildsAreCountedOnce(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BUILDTRACE_SPOOL", filepath.Join(root, "spool"))
	t.Setenv(countedEnv, "")
	cfg := admitConfig{dir: filepath.Join(root, "admit")}
	release := countBuild("cargo", "test")
	countBuild("go", "build")() // started by the counted one
	if s := readState(t, cfg); len(s.Running) != 1 || s.Running[0].Kind != kindBuild || s.Running[0].Need != 0 {
		t.Fatalf("state %+v", s)
	}
	release()
	if s := readState(t, cfg); len(s.Running) != 0 {
		t.Fatalf("a finished build leaves: %+v", s)
	}
}

func TestJobsLimitFromFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BUILDTRACE_ADMIT_JOBS", "")
	if n := jobsLimit(dir); n != defaultJobs {
		t.Fatalf("got %d", n)
	}
	for _, want := range []int{4, 0} {
		if err := os.WriteFile(filepath.Join(dir, "jobs"), []byte(strconv.Itoa(want)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if n := jobsLimit(dir); n != want {
			t.Fatalf("want %d, got %d", want, n)
		}
	}
}

// A script that closed its last browser frees its place after some seconds. When it
// opens the next one before that, it keeps it.
func TestClosedBrowserFreesThePlace(t *testing.T) {
	now := time.Unix(10_000, 0)
	ms := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	run := func(closed int64) (admitState, verdict) {
		s := admitState{Running: []ticket{{Pid: 200, Start: 200, Need: 3 * gib, Kind: "browser", Since: ms(time.Minute), Closed: closed},
			{Pid: 300, Start: 300, Need: gib, Kind: "browser", Since: ms(time.Minute)}},
			Queue: []ticket{{Pid: 100, Start: 100, Need: 3 * gib, Since: ms(0), Seen: ms(0)}}}
		f := &fakeProcs{rss: map[int]int64{100: 0, 200: 50 * mib, 300: gib}}
		return s, decide(&s, 100, 8*gib, f, now, admitConfig{jobs: 1, reserve: 4 * gib, patience: time.Minute})
	}
	for closed, ok := range map[int64]bool{0: false, ms(2 * time.Second): false, ms(6 * time.Second): true} {
		if _, d := run(closed); d.ok != ok {
			t.Errorf("closed %d: %+v", closed, d)
		}
	}
	f := &fakeProcs{rss: map[int]int64{200: 0}}
	g := &gate{cfg: admitConfig{dir: t.TempDir(), lockWait: time.Second}, view: f, pid: 200, now: func() time.Time { return now }}
	for closed, want := range map[int64]bool{ms(2 * time.Second): true, ms(6 * time.Second): false} {
		if err := withState(g.cfg, f, func(s *admitState) { *s, _ = run(closed) }); err != nil {
			t.Fatal(err)
		}
		if held, err := g.holds(); err != nil || held != want {
			t.Errorf("closed %d: held %v %v", closed, held, err)
		}
		if s := readState(t, g.cfg); want && s.Running[0].Closed != 0 || !want && len(s.Running) != 0 {
			t.Errorf("closed %d: state %+v", closed, s)
		}
	}
}

func TestPastRunsOfTheSameScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "holds.jsonl")
	lines := `{"tool":"browser","script":"/a/look.mjs","peak_mb":9000,"ran_s":80,"outcome":"done"}
{"tool":"browser","script":"/b/look.mjs","peak_mb":700,"ran_s":3,"outcome":"done"}
{"tool":"browser","script":"/a/look.mjs","predicted_mb":2700,"wait_s":4,"outcome":"waited"}
{"tool":"browser","script":"/a/look.mjs","peak_mb":2000,"ran_s":90,"outcome":"done"}
`
	if err := os.WriteFile(path, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if peak, longest, known := pastRuns(path, "/a/look.mjs"); peak != 9000*mib || longest != 90*time.Second || !known {
		t.Errorf("got %d %v %v", peak/mib, longest, known)
	}
	if _, _, known := pastRuns(path, "/c/look.mjs"); known {
		t.Error("a script that never ran is unknown")
	}
	if _, _, known := pastRuns(path, ""); known {
		t.Error("no script, no past")
	}
}

func TestTimeoutArg(t *testing.T) {
	for line, want := range map[string]time.Duration{
		"/usr/bin/timeout 100 node a.mjs":            100 * time.Second,
		"timeout -k 5 -s KILL 2m node a.mjs":         2 * time.Minute,
		"timeout --kill-after=5 --foreground 1.5h x": 90 * time.Minute,
		"timeout -k5 90s node a.mjs":                 90 * time.Second,
		"timeout 0 node a.mjs":                       0,
		"node timeout 100":                           0,
		"timeout":                                    0,
	} {
		if got := timeoutArg(strings.Fields(line)); got != want {
			t.Errorf("%s: got %v", line, got)
		}
	}
}

// Under `timeout`, a script starts while there is still time to finish, whatever
// the line says; without one it waits its full turn.
func TestHoldLeavesTimeToFinish(t *testing.T) {
	root := t.TempDir()
	for k, v := range map[string]string{"BUILDTRACE_SPOOL": filepath.Join(root, "spool"), "BUILDTRACE_ADMIT_JOBS": "1",
		"BUILDTRACE_ADMIT_RESERVE_MB": "0", "BUILDTRACE_ADMIT_POLL": "20ms", admittedEnv: "", "GPU_LOCK": ""} {
		t.Setenv(k, v)
	}
	hold := func(pid int) AdmitRecord {
		return holdFor(linuxProcs{}, holdJob{pid: pid, tool: "browser", need: smallPeak, maxWait: 1200 * time.Millisecond})
	}
	hold(sleeper(t))
	hold(sleeper(t)) // both places are taken
	c := exec.Command("timeout", "1", "sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	for b := []byte(nil); len(b) == 0; { // the kernel fills it in a moment after the start
		b, _ = os.ReadFile("/proc/" + strconv.Itoa(c.Process.Pid) + "/cmdline")
	}
	if r := hold(c.Process.Pid); r.Outcome != "late" || r.WaitS > 0.6 {
		t.Errorf("half of its second is for the run: %+v", r)
	}
	if r := hold(sleeper(t)); r.Outcome != "late" || r.WaitS < 1.1 {
		t.Errorf("no limit, so it waits as long as it may: %+v", r)
	}
}

// The waiter of a script that was killed must not stay in the line for minutes.
func TestWaiterEndsWithItsJob(t *testing.T) {
	f := &fakeProcs{avail: gib, rss: map[int]int64{100: 0, 200: gib}}
	g, _ := testGate(t, f, 100)
	hold(t, g, 200, 5*gib)
	sleep, n := g.sleep, 0
	g.sleep = func(d time.Duration) {
		sleep(d)
		if n++; n == 3 {
			delete(f.rss, 100)
		}
		if n > 5 {
			t.Fatal("still waiting")
		}
	}
	if r, err := g.wait(4*gib, "look.mjs"); err == nil {
		t.Fatalf("got %+v", r)
	}
}
