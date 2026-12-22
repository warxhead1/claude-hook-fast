package buildtrace

// How jobs leave the queue, run through the shim on real processes.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// A caller that holds the card must not wait for memory: its job is counted and
// starts. A caller that merely has the lock file open holds nothing.
func TestShimUnderTheCardLockNeverWaits(t *testing.T) {
	for _, held := range []bool{true, false} {
		s := newShimBlender(t)
		lock, err := os.OpenFile(filepath.Join(s.root, "gpu.lock"), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if held {
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
		}
		out, err := s.cmd("GPU_LOCK=").Output()
		lock.Close()
		if err != nil {
			t.Fatalf("%q %v", out, err)
		}
		want := map[bool]string{true: "gpu", false: "timeout"}[held]
		if a := s.last(t); a == nil || a.Outcome != want {
			t.Fatalf("held=%v: want %s, got %+v", held, want, a)
		}
	}
}

// With nothing admitted running, waiting frees nothing of ours.
func TestShimAloneStartsSoon(t *testing.T) {
	s := newShimBlender(t)
	if out, err := s.cmd("BUILDTRACE_ADMIT_MAX_WAIT=10s", "BUILDTRACE_ADMIT_IDLE=200ms").Output(); err != nil {
		t.Fatalf("%q %v", out, err)
	}
	if a := s.last(t); a == nil || a.Outcome != "alone" || a.WaitS > 5 {
		t.Fatalf("record %+v", a)
	}
}

// Jobs that reach the limit together start one by one: here each next one only
// after the last has ended (gap is long), or after gap (the jobs are long).
func TestShimLimitStartsOneAtATime(t *testing.T) {
	for name, tc := range map[string]struct{ sleep, gap string }{
		"after the last ended": {"1", "60s"},
		"after the gap":        {"5", "1s"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShimBlender(t)
			real := filepath.SplitList(s.path)[1]
			if err := os.WriteFile(filepath.Join(real, "blender"), []byte("#!/bin/sh\nsleep "+tc.sleep+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			// A job that stays running, so the alone rule does not apply.
			me := os.Getpid()
			state, _ := json.Marshal(admitState{Running: []ticket{{Pid: me, Start: linuxProcs{}.start(me), Need: int64(gib)}}})
			_ = os.MkdirAll(filepath.Join(s.root, "admit"), 0o755)
			if err := os.WriteFile(filepath.Join(s.root, "admit", "state.json"), state, 0o644); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 3)
			for range 3 {
				c := s.cmd("BUILDTRACE_ADMIT_MAX_WAIT=500ms", "BUILDTRACE_ADMIT_GAP="+tc.gap)
				go func() { done <- c.Run() }()
			}
			for range 3 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			var starts []time.Time
			for _, r := range spoolRecords(t, filepath.Join(s.root, "spool")) {
				at, err := time.Parse(time.RFC3339Nano, r.Start)
				if err != nil || r.Admit == nil || r.Admit.Outcome != "timeout" {
					t.Fatalf("record %s %+v", strconv.Quote(r.Start), r.Admit)
				}
				starts = append(starts, at)
			}
			slices.SortFunc(starts, time.Time.Compare)
			for i := 1; i < len(starts); i++ {
				if d := starts[i].Sub(starts[i-1]); d < 800*time.Millisecond {
					t.Errorf("starts %d and %d only %s apart", i-1, i, d)
				}
			}
			if len(starts) != 3 {
				t.Fatalf("%d records", len(starts))
			}
		})
	}
}
