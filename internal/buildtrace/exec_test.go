package buildtrace

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as buildtrace: with BT_HELPER=1 it runs Main, and
// BT_PANIC=<point> makes the traced path panic there.
func TestMain(m *testing.M) {
	if os.Getenv("BT_HELPER") == "1" {
		p, ready := os.Getenv("BT_PANIC"), os.Getenv("BT_READY")
		testHook = func(point string) {
			if point == p {
				panic("injected at " + point)
			}
			if point == "forwarding" && ready != "" {
				_ = os.WriteFile(ready, []byte("1"), 0o644)
			}
		}
		args := os.Args
		if os.Getenv("BT_AS_SHIM") == "" {
			args = append([]string{"buildtrace"}, os.Args[1:]...)
		}
		os.Exit(Main(args))
	}
	os.Exit(m.Run())
}

func helper(t *testing.T, spool string, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), "BT_HELPER=1", "BUILDTRACE_SPOOL="+spool, "BUILDTRACE_RUN=")
	return cmd
}

func spoolRecords(t *testing.T, dir string) []Record {
	t.Helper()
	var out []Record
	for _, p := range spoolFiles(dir) {
		recs, _, _, err := readLines(p, 0)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, recs...)
	}
	return out
}

func TestExitCodesPreserved(t *testing.T) {
	spool := t.TempDir()
	for _, code := range []int{0, 1, 7, 125, 255} {
		cmd := helper(t, spool, "exec", "--", "sh", "-c", "exit "+strconv.Itoa(code))
		err := cmd.Run()
		got := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			got = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != code {
			t.Errorf("exit %d: wrapper exited %d", code, got)
		}
	}
	recs := spoolRecords(t, spool)
	if len(recs) != 5 || recs[2].Exit != 7 {
		t.Fatalf("want 5 records with exit 7 third, got %+v", recs)
	}
	if recs[0].Tool != "sh" || recs[0].WallS < 0 || recs[0].Pid == 0 {
		t.Errorf("record fields: %+v", recs[0])
	}
}

func TestToolSignalDeathIsReproduced(t *testing.T) {
	spool := t.TempDir()
	cmd := helper(t, spool, "exec", "--", "sh", "-c", "kill -TERM $$")
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("want an exit error, got %v", err)
	}
	ws := ee.Sys().(syscall.WaitStatus)
	if !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("wrapper should die by SIGTERM like the tool, got %v", ws)
	}
	recs := spoolRecords(t, spool)
	if len(recs) != 1 || recs[0].Signal != "SIGTERM" || recs[0].Exit != 143 {
		t.Fatalf("record: %+v", recs)
	}
}

// startTrapper runs a tool that traps a signal, writes its pid, and exits 42 on the signal.
func startTrapper(t *testing.T, spool, sig string) (*exec.Cmd, string) {
	t.Helper()
	dir := t.TempDir()
	pidf := filepath.Join(dir, "pid")
	script := "trap 'exit 42' " + sig + "; echo $$ > " + pidf + "; while :; do sleep 0.05; done"
	ready := filepath.Join(dir, "ready")
	cmd := helper(t, spool, "exec", "--", "sh", "-c", script)
	cmd.Env = append(cmd.Env, "BT_READY="+ready)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { b, _ := os.ReadFile(pidf); return len(strings.TrimSpace(string(b))) > 0 })
	waitFor(t, func() bool { _, err := os.Stat(ready); return err == nil })
	return cmd, pidf
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestSignalsForwardedToTool(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{{"TERM", syscall.SIGTERM}, {"HUP", syscall.SIGHUP}, {"INT", syscall.SIGINT}, {"USR1", syscall.SIGUSR1}} {
		t.Run(tc.name, func(t *testing.T) {
			spool := t.TempDir()
			cmd, _ := startTrapper(t, spool, tc.name)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 42 {
				t.Fatalf("tool should trap %s and exit 42 through the wrapper, got %v", tc.name, err)
			}
		})
	}
}

func TestKilledWrapperTakesToolDown(t *testing.T) {
	cmd, pidf := startTrapper(t, t.TempDir(), "TERM")
	b, _ := os.ReadFile(pidf)
	tool, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	waitFor(t, func() bool { return syscall.Kill(tool, 0) == syscall.ESRCH })
}

func TestStdioAndEnvPassThrough(t *testing.T) {
	cmd := helper(t, t.TempDir(), "exec", "--", "sh", "-c", `cat; printf '%s|%s' "$BT_PROBE" "${BUILDTRACE_RUN:+set}"`)
	cmd.Env = append(cmd.Env, "BT_PROBE=probe value")
	cmd.Stdin = strings.NewReader("from stdin\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "from stdin\nprobe value|set" {
		t.Fatalf("got %q", out)
	}
}

func TestNestedRunRecordsParent(t *testing.T) {
	spool := t.TempDir()
	self, _ := os.Executable()
	inner := "BT_HELPER=1 " + self + " exec -- true"
	if err := helper(t, spool, "exec", "--", "sh", "-c", inner).Run(); err != nil {
		t.Fatal(err)
	}
	recs := spoolRecords(t, spool)
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %d", len(recs))
	}
	inner0, outer := recs[0], recs[1] // the inner run finishes first
	if inner0.Parent != outer.ID || outer.Parent != "" {
		t.Fatalf("inner parent %q, outer id %q parent %q", inner0.Parent, outer.ID, outer.Parent)
	}
}

// A gate preamble names its repo with --dir, and a flag this build does not know is skipped.
func TestExecDirAndUnknownFlag(t *testing.T) {
	spool := t.TempDir()
	repo := filepath.Join(t.TempDir(), "gated")
	git(t, filepath.Dir(repo), "init", "-q", "-b", "main", repo)
	if err := helper(t, spool, "exec", "--tool", "gate.sh", "--verb", "gate", "--dir", repo, "--future", "--", "true").Run(); err != nil {
		t.Fatal(err)
	}
	recs := spoolRecords(t, spool)
	if len(recs) != 1 || recs[0].Tool != "gate.sh" || recs[0].Verb != "gate" ||
		recs[0].Git == nil || recs[0].Git.Toplevel != repo || recs[0].Git.Branch != "main" {
		t.Fatalf("got %+v", recs)
	}
}

// A broken spool, or a panic anywhere before the tool starts, runs the tool untraced.
func TestBrokenSpoolRunsUntraced(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	cases := map[string][]string{
		"spool is a file":     {"BUILDTRACE_SPOOL=" + filepath.Join(blocker, "spool")},
		"spool dir read-only": {"BUILDTRACE_SPOOL=" + filepath.Join(ro, "spool")},
		"panic before open":   {"BT_PANIC=open"},
		"panic before start":  {"BT_PANIC=start"},
		"panic while writing": {"BT_PANIC=write"},
		"kill switch":         {"BUILDTRACE_OFF=1"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			cmd := helper(t, t.TempDir(), "exec", "--", "sh", "-c", "echo ran; exit 3")
			cmd.Env = append(cmd.Env, env...)
			out, err := cmd.Output()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 3 || string(out) != "ran\n" {
				t.Fatalf("tool must run with its exit code: out %q err %v", out, err)
			}
		})
	}
}

func TestMissingToolIs127(t *testing.T) {
	err := helper(t, t.TempDir(), "exec", "--", "no-such-tool-buildtrace").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 127 {
		t.Fatalf("want 127, got %v", err)
	}
}

// A shim named after a tool finds the next one on PATH, never itself.
func TestShimFindsRealToolAndClassifies(t *testing.T) {
	self, _ := os.Executable()
	shims, real, spool := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(self, filepath.Join(shims, "go")); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\necho real-go \"$@\"\n"
	if err := os.WriteFile(filepath.Join(real, "go"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		cmd := exec.Command(filepath.Join(shims, "go"), args...)
		cmd.Env = append(os.Environ(), "BT_HELPER=1", "BT_AS_SHIM=1", "BUILDTRACE_SPOOL="+spool,
			"PATH="+shims+":"+real+":/usr/bin:/bin")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := run("test", "./..."); got != "real-go test -json ./...\n" {
		t.Fatalf("got %q", got)
	}
	if got := run("env", "GOPATH"); got != "real-go env GOPATH\n" {
		t.Fatalf("got %q", got)
	}
	recs := spoolRecords(t, spool)
	if len(recs) != 1 || recs[0].Tool != "go" || recs[0].Verb != "test" {
		t.Fatalf("only `go test` is traced, got %+v", recs)
	}
}

func TestSpoolLinesAreWholeUnderConcurrency(t *testing.T) {
	spool := t.TempDir()
	var cmds []*exec.Cmd
	for i := 0; i < 24; i++ {
		c := helper(t, spool, "exec", "--", "true", strings.Repeat("a", 150), strconv.Itoa(i))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	f, _ := os.Open(spoolFiles(spool)[0])
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	n := 0
	for sc.Scan() {
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("torn line %q: %v", sc.Text(), err)
		}
		n++
	}
	if n != 24 {
		t.Fatalf("want 24 lines, got %d", n)
	}
}
