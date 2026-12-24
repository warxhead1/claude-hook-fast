package buildtrace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
		return holdFor(linuxProcs{}, pid, "browser", "look.mjs", smallPeak, 200*time.Millisecond)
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
	if r := holdFor(linuxProcs{}, d, "lab", "scene", 400*mib, 200*time.Millisecond); r.Outcome != "small" {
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
