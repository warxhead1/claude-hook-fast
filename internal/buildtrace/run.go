// Package buildtrace records one JSON line per build or test invocation.
//
// The hot path (`buildtrace exec -- tool args`, or a PATH shim named after the
// tool) opens the spool, starts the tool, gathers identity while it runs, waits,
// reads rusage from wait4 and appends one line with O_APPEND. Anything that goes
// wrong before the tool starts makes it exec the tool untraced. Anything that
// goes wrong after only loses the record.
package buildtrace

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Main is the whole program. It returns an exit code, or never returns when it
// execs the tool directly.
func Main(argv []string) int {
	name := filepath.Base(argv[0])
	if strings.HasPrefix(name, "buildtrace") {
		if len(argv) < 2 {
			usage()
			return 2
		}
		switch argv[1] {
		case "exec":
			return cmdExec(argv[2:])
		case "query":
			return cmdQuery(argv[2:])
		case "publish":
			return cmdPublish(argv[2:])
		case "hold":
			return cmdHold(argv[2:])
		case "testbin":
			return cmdTestBin(argv[2:])
		case "-h", "--help", "help":
			usage()
			return 0
		}
		usage()
		return 2
	}
	return shim(name, argv[1:])
}

// ShimMarker is a string the installer greps for, so it only ever replaces its
// own copies on PATH, never a real tool that took the name.
const ShimMarker = "buildtrace-shim-marker-v1"

func usage() {
	fmt.Fprint(os.Stderr, ShimMarker+`
usage:
  buildtrace exec [--tool T] [--verb V] [--dir D] -- <tool> [args...]
  buildtrace query [--since 24h] [--spool DIR] [--limit N]
  buildtrace publish [--nervous BIN] [--spool DIR] [--dry-run]
  buildtrace testbin <program> [args...]   cargo's target runner: records each test's time (tests.go)
  buildtrace hold --pid P --tool T [--verb V] [--need-mb N] [--max-wait 30s]
A copy named after a tool (go, make, npm, pytest, python3, blender) runs it as a shim.
`)
}

// shim runs when the binary is invoked under a tool's name.
func shim(name string, args []string) int {
	real, err := lookReal(name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "buildtrace: %s: command not found\n", name)
		return 127
	}
	defer func() {
		if recover() != nil {
			execDirect(real, args)
		}
	}()
	tool, verb, dir, traced := classify(name, args)
	if !traced || disabled() {
		execDirect(real, args)
	}
	return traceRun(real, args, tool, verb, dir)
}

func cmdExec(args []string) int {
	tool, verb, dirFlag := "", "", ""
	for len(args) > 0 && args[0] != "--" {
		switch {
		case args[0] == "--tool" && len(args) > 1:
			tool, args = args[1], args[2:]
		case args[0] == "--verb" && len(args) > 1:
			verb, args = args[1], args[2:]
		case args[0] == "--dir" && len(args) > 1: // where to read git identity from
			dirFlag, args = args[1], args[2:]
		default: // an unknown flag (a newer caller) must not stop the tool
			args = args[1:]
		}
	}
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "buildtrace exec: need -- <tool> [args...]")
		return 2
	}
	cmd, rest := args[1], args[2:]
	real, err := resolve(cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "buildtrace: %s: command not found\n", cmd)
		return 127
	}
	ct, cv, dir, _ := classify(filepath.Base(cmd), rest)
	if tool == "" {
		tool = ct
	}
	if verb == "" {
		verb = cv
	}
	if dirFlag != "" {
		dir = dirFlag
	}
	if disabled() {
		execDirect(real, rest)
	}
	return traceRun(real, rest, tool, verb, dir)
}

// disabled reports the kill switches: BUILDTRACE_OFF=1 or an `off` file beside the spool.
func disabled() bool {
	if os.Getenv("BUILDTRACE_OFF") == "1" {
		return true
	}
	_, err := os.Stat(filepath.Join(filepath.Dir(spoolDir()), "off"))
	return err == nil
}

// execDirect replaces this process with the tool. argv[0] is the tool's absolute
// path, so programs that derive their home from argv[0] (python's sys.executable)
// see the real binary, not the shim.
func execDirect(real string, args []string) {
	err := syscall.Exec(real, append([]string{real}, args...), os.Environ())
	fmt.Fprintf(os.Stderr, "buildtrace: exec %s: %v\n", real, err)
	os.Exit(126)
}

// lendScripts gives a headless Blender the start-up scripts of this machine, from the folder or link `blender-scripts`
// beside the spool. They load even with --factory-startup. COALBEARER keeps one there that draws pictures on the big card
// when it has room. Without the folder nothing changes.
func lendScripts(real string, args []string) {
	const name = "BLENDER_SYSTEM_SCRIPTS"
	dir, err := filepath.EvalSymlinks(filepath.Join(filepath.Dir(spoolDir()), "blender-scripts"))
	if err != nil || !headlessBlender(real, args) {
		return
	}
	if had := os.Getenv(name); had != "" {
		dir = had + string(os.PathListSeparator) + dir
	}
	os.Setenv(name, dir)
}

// testHook lets tests break the traced path at a named point.
var testHook = func(point string) {}

// forwarded are passed on to the tool. A signal the caller already ignores is
// left ignored, so the tool inherits SIG_IGN exactly as it would untraced.
var forwarded = []os.Signal{syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP,
	syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGALRM}

// traceRun opens the spool, starts the tool and records it. Before the tool
// starts, any failure (spool unwritable, a panic, a start error that is not the
// tool's own) falls back to execDirect, so the tool always runs.
//
// Everything after the fork runs on the main thread: identity is read while the
// tool runs, then wait4 blocks until it exits. No goroutine hop sits between
// the tool's exit and ours, which matters on a loaded box.
func traceRun(real string, args []string, tool, verb, dir string) (code int) {
	t0 := time.Now()
	started := false
	defer func() {
		if r := recover(); r != nil && !started {
			execDirect(real, args)
		}
	}()

	lendScripts(real, args)

	// Headless Blender may wait here; a build is only counted.
	admission, release := admit(real, args, verb, dir)
	if admission == nil {
		release = countBuild(tool, verb)
	}
	var waited time.Duration
	if admission != nil {
		waited = time.Duration(admission.WaitS * float64(time.Second))
	}

	testHook("open")
	spool := openSpool(time.Now())
	if spool < 0 {
		execDirect(real, args)
	}

	rec := &Record{V: 1, ID: newID(t0.Add(waited)), Tool: tool, Verb: verb, Argv: redactArgs(args), Pid: os.Getpid(), Admit: admission}
	rec.Parent = os.Getenv("BUILDTRACE_RUN")
	run, stdout := args, uintptr(1)
	tap := instrument(tool, verb, dir, args)
	if tap != nil {
		run, stdout = goJSONArgs(args), tap.w.Fd()
	}
	env := withRun(os.Environ(), rec.ID)

	var sigs []os.Signal
	for _, s := range forwarded {
		if !signal.Ignored(s) {
			sigs = append(sigs, s)
		}
	}

	// Pdeathsig fires when the forking OS thread exits. Go only ends a thread
	// when a locked goroutine exits, which never happens here, so no
	// LockOSThread: a locked main goroutine costs an M handoff on every block.
	testHook("start")
	pid, err := syscall.ForkExec(real, append([]string{real}, run...), &syscall.ProcAttr{
		Env: env, Files: []uintptr{0, stdout, 2}, Sys: &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}})
	if err != nil {
		spool.Close()
		if errors.Is(err, syscall.ENOENT) {
			release()
			fmt.Fprintf(os.Stderr, "buildtrace: %s: %v\n", real, err)
			return 127
		}
		execDirect(real, args)
	}
	started = true
	start := time.Now()
	if tap != nil {
		tap.start()
	}
	uncap := func() int64 { return 0 }
	if headlessBlender(real, args) {
		uncap = capWatch(pid, capLimit(), sayStderr)
	}
	rec.PreUs = max(0, start.Sub(t0)-waited).Microseconds() // the gate's own wait is in admit.wait_s
	id := safeIdentity(dir, tool, verb)

	var ws syscall.WaitStatus
	var ru syscall.Rusage
	// A tool that already exited never needs signal forwarding. Otherwise
	// Notify now, after the fork and the identity reads: each signal it
	// enables is a round trip to the runtime's signal thread, milliseconds on
	// a loaded box, and the tool should not wait for that. A signal in the gap
	// kills this process, and Pdeathsig then kills the tool, which is what
	// that signal meant.
	wpid, _ := syscall.Wait4(pid, &ws, syscall.WNOHANG, &ru)
	signals := make(chan os.Signal, 8)
	if wpid != pid {
		if len(sigs) > 0 { // Notify with no signals would catch every signal
			signal.Notify(signals, sigs...)
		}
		testHook("forwarding")
		go func() {
			for s := range signals {
				forward(pid, s)
			}
		}()
		for {
			_, err := syscall.Wait4(pid, &ws, 0, &ru)
			if err != syscall.EINTR {
				break
			}
		}
	}
	end := time.Now()
	signal.Stop(signals)
	rec.CapHitMB = uncap() / mib
	release()
	if tap != nil {
		tap.finish(rec.ID)
	}

	code, sig := exitOf(ws)
	finish(spool, rec, &ru, start, end, code, sig, id)
	spool.Close()
	if sig != 0 {
		dieBy(sig)
	}
	return code
}

// safeIdentity never panics: a broken identity read costs the fields, not the run.
func safeIdentity(dir, tool, verb string) (id identity) {
	defer func() {
		if recover() != nil {
			id = identity{Partial: true}
		}
	}()
	return gatherIdentity(dir, tool, verb)
}

// finish fills in the record and appends it. It never panics outward.
func finish(spool spoolFD, rec *Record, ru *syscall.Rusage, start, end time.Time, code int, sig syscall.Signal, id identity) {
	defer func() { _ = recover() }()
	rec.Start = start.UTC().Format(time.RFC3339Nano)
	rec.WallS = round3(end.Sub(start).Seconds())
	rec.Exit = code
	if sig != 0 {
		rec.Signal = signalName(sig)
	}
	rec.UserS = round3(float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6)
	rec.SysS = round3(float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6)
	rec.MaxRSSKB = ru.Maxrss
	id.apply(rec, end)
	testHook("write")
	writeRecord(spool, rec)
}

// forward passes a signal on to the tool. SIGINT and SIGQUIT from the terminal
// already reach the tool (same foreground process group), so those are only
// forwarded when this process is not in the terminal's foreground group.
func forward(pid int, sig os.Signal) {
	if sig == syscall.SIGINT || sig == syscall.SIGQUIT {
		if inForeground() {
			return
		}
	}
	_ = syscall.Kill(pid, sig.(syscall.Signal))
}

func inForeground() bool {
	for _, fd := range []int{0, 1, 2} {
		var pg int32
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&pg)))
		if e == 0 {
			return int(pg) == syscall.Getpgrp()
		}
	}
	return false
}

func exitOf(ws syscall.WaitStatus) (int, syscall.Signal) {
	if ws.Signaled() {
		return 128 + int(ws.Signal()), ws.Signal()
	}
	return ws.ExitStatus(), 0
}

// dieBy ends this process with the tool's signal, so the caller's shell sees
// WIFSIGNALED exactly as it would for the untraced tool.
func dieBy(sig syscall.Signal) {
	signal.Reset()
	// Go's runtime keeps its own handler even after Reset (and ignores a SIGPIPE
	// it did not cause), so set SIG_DFL in the kernel directly before raising.
	act := struct {
		handler, flags, restorer uintptr
		mask                     uint64
	}{handler: 0}
	syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&act)), 0, 8, 0, 0)
	_ = syscall.Kill(os.Getpid(), sig)
	time.Sleep(100 * time.Millisecond)
	os.Exit(128 + int(sig))
}

// resolve finds the executable for `buildtrace exec -- cmd`.
func resolve(cmd string) (string, error) {
	if strings.Contains(cmd, "/") {
		abs, err := filepath.Abs(cmd)
		if err != nil {
			return "", err
		}
		if st, err := os.Stat(abs); err != nil || st.IsDir() {
			return "", os.ErrNotExist
		}
		return abs, nil
	}
	return lookReal(cmd)
}

// lookReal searches PATH for `name`, skipping any file that is this binary, so a
// shim never finds itself.
func lookReal(name string) (string, error) {
	self, _ := os.Executable()
	var selfSt os.FileInfo
	if self != "" {
		selfSt, _ = os.Stat(self)
	}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if d == "" {
			d = "."
		}
		p := filepath.Join(d, name)
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
			continue
		}
		if selfSt != nil && os.SameFile(st, selfSt) {
			continue
		}
		if !filepath.IsAbs(p) {
			if abs, err := filepath.Abs(p); err == nil {
				p = abs
			}
		}
		return p, nil
	}
	return "", os.ErrNotExist
}

// withRun sets BUILDTRACE_RUN in place. Appending a second copy would not work:
// Go and most libcs read the first occurrence of a duplicated variable.
func withRun(env []string, id string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, "BUILDTRACE_RUN=") {
			out = append(out, e)
		}
	}
	return append(out, "BUILDTRACE_RUN="+id)
}
