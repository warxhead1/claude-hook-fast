package buildtrace

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// grows holds mb megabytes in a child of the fake Blender, the way a script that
// starts a worker does, then would run for a minute.
func grows(t *testing.T, s shimBlender, mb string) {
	t.Helper()
	fake := "#!/bin/sh\npython3 -c 'import sys,time\nb=bytearray(" + mb + "<<20)\nprint(\"grown\",flush=True)\ntime.sleep(60 if " + mb + ">100 else 0)'\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(strings.Split(s.path, ":")[1]+"/x"), "blender"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCapStopsOnlyTheJobThatOutgrowsIt(t *testing.T) {
	for name, tc := range map[string]struct {
		mb, cap string
		args    []string
		stopped bool
	}{
		"over the cap":         {mb: "300", cap: "150", stopped: true},
		"under the cap":        {mb: "50", cap: "150"},
		"no cap":               {mb: "50", cap: "0"},
		"interactive, over it": {mb: "90", cap: "10", args: []string{"scene.blend"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newShimBlender(t)
			grows(t, s, tc.mb)
			c := s.cmd("BUILDTRACE_BLENDER_CAP_MB="+tc.cap, "BUILDTRACE_ADMIT_OFF=1")
			if tc.args != nil {
				c.Args = append(c.Args[:1], tc.args...)
			}
			var stderr bytes.Buffer
			c.Stderr = &stderr
			start := time.Now()
			err := c.Run()
			recs := spoolRecords(t, filepath.Join(s.root, "spool"))
			var rec Record
			if len(recs) > 0 { // interactive Blender leaves none
				rec = recs[len(recs)-1]
			}
			said := strings.Contains(stderr.String(), "BUILDTRACE_BLENDER_CAP_MB=")
			if !tc.stopped {
				if err != nil || said || rec.CapHitMB != 0 {
					t.Fatalf("must run to its end: %v %q %+v", err, stderr.String(), rec)
				}
				return
			}
			ee, _ := err.(*exec.ExitError)
			if ee == nil || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
				t.Fatalf("must end by SIGTERM: %v %q", err, stderr.String())
			}
			if !said || rec.CapHitMB < 150 || time.Since(start) > 20*time.Second {
				t.Fatalf("stderr %q record %+v after %s", stderr.String(), rec, time.Since(start))
			}
			if left, _ := exec.Command("pgrep", "-f", "bytearray\\("+tc.mb+"<<20").Output(); len(left) > 0 {
				t.Fatalf("the worker outlived the cap: %s", left)
			}
		})
	}
}

func TestCapLimitSources(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BUILDTRACE_SPOOL", filepath.Join(root, "spool"))
	t.Setenv("BUILDTRACE_BLENDER_CAP_MB", "")
	if got := capLimit(); got != defaultCap {
		t.Fatalf("default %d", got)
	}
	if err := os.MkdirAll(filepath.Join(root, "admit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "admit", "blender-cap-mb"), []byte("20000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := capLimit(); got != 20000*mib {
		t.Fatalf("from the file %d", got)
	}
	t.Setenv("BUILDTRACE_BLENDER_CAP_MB", "0")
	if got := capLimit(); got != 0 {
		t.Fatalf("the environment goes first: %d", got)
	}
}
