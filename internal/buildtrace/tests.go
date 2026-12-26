package buildtrace

// Per-test times. A traced test command leaves one line per test binary, package or
// pytest session in ~/data2/buildtrace/tests/tests-YYYY-MM-DD.jsonl:
//
//   cargo   the target runner is `buildtrace testbin`. It asks libtest for its own times and
//           takes them out of the output again. A runner is no part of cargo's fingerprint.
//   go      `go test` gets -json, which Go still caches (-exec would switch the cache off).
//           The plain output is written from the events.
//   pytest  a plugin (nervous-bus adapters/test-lens) writes the line.
//
// Off switches: BUILDTRACE_TESTS_OFF=1 or a file `tests-off` beside the spool. When anything
// here is unsure about a command, the command runs as it was given.

import (
	"bufio"
	"bytes"
	"debug/elf"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// TestTime is one test: name, milliseconds, and ok, FAIL or ign.
type TestTime struct {
	Name   string
	MS     float64
	Status string
}

func (t TestTime) MarshalJSON() ([]byte, error) { return json.Marshal([]any{t.Name, t.MS, t.Status}) }

// TestRun is one line of the tests spool. Run is the id of the command's line in the runs spool,
// which holds the repo, the worktree and who asked.
type TestRun struct {
	V      int        `json:"v"`
	Run    string     `json:"run,omitempty"`
	Start  string     `json:"start"`
	Lang   string     `json:"lang"`
	Unit   string     `json:"unit"`            // crate test binary, Go package or pytest root
	Build  string     `json:"build,omitempty"` // same value: same machine code
	Args   []string   `json:"args,omitempty"`
	Cwd    string     `json:"cwd"`
	WallS  float64    `json:"wall_s"`
	CPUS   float64    `json:"cpu_s,omitempty"`
	RSSKB  int64      `json:"max_rss_kb,omitempty"`
	Exit   int        `json:"exit"`
	Cached bool       `json:"cached,omitempty"`
	N      int        `json:"n"`
	FastN  int        `json:"fast_n,omitempty"` // tests left out of the list because they are quick
	FastMS float64    `json:"fast_ms,omitempty"`
	Tests  []TestTime `json:"tests"`
}

const (
	runnerVar = "CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_RUNNER"
	listAll   = 200 // a run with more tests than this lists only those of listMS or more
	listMS    = 5.0
)

func testsOff() bool {
	if os.Getenv("BUILDTRACE_TESTS_OFF") == "1" {
		return true
	}
	_, err := os.Stat(filepath.Join(filepath.Dir(spoolDir()), "tests-off"))
	return err == nil
}

func testsDir() string { return filepath.Join(filepath.Dir(spoolDir()), "tests") }

func (r *TestRun) add(all []TestTime) {
	r.N = len(all)
	r.Tests = []TestTime{}
	for _, t := range all {
		if len(all) > listAll && t.MS < listMS && t.Status != "FAIL" {
			r.FastN++
			r.FastMS += t.MS
			continue
		}
		r.Tests = append(r.Tests, t)
	}
	r.FastMS = round3(r.FastMS)
}

func (r *TestRun) save() {
	defer func() { _ = recover() }()
	r.V = 1
	if r.Run == "" {
		r.Run = os.Getenv("BUILDTRACE_RUN")
	}
	if r.Cwd == "" {
		r.Cwd, _ = os.Getwd()
	}
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	dir := testsDir()
	path := filepath.Join(dir, "tests-"+time.Now().UTC().Format("2006-01-02")+".jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if os.IsNotExist(err) && os.MkdirAll(dir, 0o755) == nil {
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	}
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// instrument prepares a traced test command. It changes the environment for cargo and pytest and
// returns a tap for go. It never fails: nil means nothing to do.
func instrument(tool, verb, dir string, args []string) *goTap {
	if testsOff() {
		return nil
	}
	switch {
	case tool == "cargo" && (verb == "test" || verb == "t" || verb == "nextest"):
		if self, err := os.Executable(); err == nil && os.Getenv(runnerVar) == "" && !ownRunner(dir) && !strings.Contains(self, " ") {
			os.Setenv(runnerVar, self+" testbin")
		}
	case tool == "pytest":
		plug := filepath.Join(filepath.Dir(spoolDir()), "pytest-plugin")
		if _, err := os.Stat(filepath.Join(plug, "bt_testlens.py")); err != nil || isolatedPython(args) {
			return nil
		}
		os.Setenv("PYTHONPATH", joinList(os.Getenv("PYTHONPATH"), plug, ":"))
		os.Setenv("PYTEST_PLUGINS", joinList(os.Getenv("PYTEST_PLUGINS"), "bt_testlens", ","))
		os.Setenv("BUILDTRACE_TESTS_DIR", testsDir())
	case tool == "go" && verb == "test" && goWantsTimes(args):
		return newGoTap(slices.Contains(args, "-v") || slices.Contains(args, "-v=true"))
	}
	return nil
}

func joinList(have, add, sep string) string {
	if have == "" {
		return add
	}
	if slices.Contains(strings.Split(have, sep), add) {
		return have
	}
	return have + sep + add
}

// isolatedPython: -I and -E ignore PYTHONPATH, so pytest could not import the plugin.
func isolatedPython(args []string) bool {
	for _, a := range args {
		if a == "-m" {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "IE") {
			return true
		}
	}
	return false
}

// ownRunner: a repo that sets its own target runner keeps it.
func ownRunner(dir string) bool {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	dir, _ = filepath.Abs(dir)
	for {
		for _, n := range []string{"config.toml", "config"} {
			if b, err := readSmall(filepath.Join(dir, ".cargo", n)); err == nil && bytes.Contains(b, []byte("runner")) {
				return true
			}
		}
		up := filepath.Dir(dir)
		if up == dir {
			return false
		}
		dir = up
	}
}

// ---- Rust ----

var testBinary = regexp.MustCompile(`/(?:deps|out)/([\w-]+)-[0-9a-f]{16}$`)

// cmdTestBin is cargo's target runner: argv is the program cargo built, then its arguments.
func cmdTestBin(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	bin, rest := args[0], args[1:]
	m := testBinary.FindStringSubmatch(bin)
	if m == nil || testsOff() || slices.ContainsFunc(rest, func(a string) bool {
		return a == "--list" || a == "--help" || a == "-h" || a == "--bench" || strings.HasPrefix(a, "--format") ||
			strings.HasPrefix(a, "-Z") || strings.HasPrefix(a, "--report-time") || strings.HasPrefix(a, "--logfile")
	}) {
		execDirect(bin, rest)
	}
	run := &TestRun{Lang: "rust", Unit: m[1], Args: redactArgs(rest)}
	if os.Getenv("NEXTEST") == "1" { // one process per test: its wall time is the test's time
		code, sig := run.exec(bin, rest, os.Environ(), nil)
		if name := firstWord(rest); name != "" {
			run.add([]TestTime{{name, round3(run.WallS * 1000), status(code)}})
		}
		run.save()
		return end(code, sig)
	}
	var all []TestTime
	env, argv, filter := os.Environ(), rest, (func(io.Reader))(nil)
	timed, build := inspect(bin)
	run.Build = build
	if timed && !isTerminal(1) {
		env = append(env, "RUSTC_BOOTSTRAP=1")
		argv = append(slices.Clone(rest), "-Z", "unstable-options", "--report-time")
		filter = func(r io.Reader) { all = libtestTimes(r, os.Stdout) }
	}
	code, sig := run.exec(bin, argv, env, filter)
	run.add(all)
	run.save()
	return end(code, sig)
}

func status(code int) string {
	if code == 0 {
		return "ok"
	}
	return "FAIL"
}

func end(code int, sig syscall.Signal) int {
	if sig != 0 {
		dieBy(sig)
	}
	return code
}

// exec runs the binary, with its stdout through filter when there is one, and fills in the cost.
func (r *TestRun) exec(bin string, args, env []string, filter func(io.Reader)) (int, syscall.Signal) {
	out, done := uintptr(1), make(chan struct{})
	var pr, pw *os.File
	if filter != nil {
		var err error
		if pr, pw, err = os.Pipe(); err != nil {
			execDirect(bin, args)
		}
		out = pw.Fd()
	}
	t0 := time.Now()
	pid, err := syscall.ForkExec(bin, append([]string{bin}, args...), &syscall.ProcAttr{
		Env: env, Files: []uintptr{0, out, 2}, Sys: &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}})
	if err != nil {
		execDirect(bin, args)
	}
	if filter != nil {
		pw.Close()
		go func() { defer close(done); filter(pr) }()
	}
	var ws syscall.WaitStatus
	var ru syscall.Rusage
	for {
		if _, err := syscall.Wait4(pid, &ws, 0, &ru); err != syscall.EINTR {
			break
		}
	}
	if filter != nil {
		waitOutput(done)
	}
	r.Start = t0.UTC().Format(time.RFC3339Nano)
	r.WallS = round3(time.Since(t0).Seconds())
	r.CPUS = round3(float64(ru.Utime.Sec+ru.Stime.Sec) + float64(ru.Utime.Usec+ru.Stime.Usec)/1e6)
	r.RSSKB = ru.Maxrss
	code, sig := exitOf(ws)
	r.Exit = code
	return code, sig
}

// waitOutput lets the last output through. A process the test left behind can hold the pipe open
// for ever, so the wait has an end.
func waitOutput(done chan struct{}) {
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// inspect reads the program's sections: whether it is a libtest harness that can report times,
// and a checksum of its machine code.
func inspect(bin string) (timed bool, build string) {
	defer func() { _ = recover() }()
	f, err := elf.Open(bin)
	if err != nil {
		return false, ""
	}
	defer f.Close()
	if s := f.Section(".rodata"); s != nil {
		if b, err := s.Data(); err == nil {
			timed = bytes.Contains(b, []byte("report-time"))
		}
	}
	if s := f.Section(".text"); s != nil {
		h := crc32.New(crc32.MakeTable(crc32.Castagnoli))
		if _, err := io.CopyBuffer(h, s.Open(), make([]byte, 1<<20)); err == nil {
			build = fmt.Sprintf("%08x-%x", h.Sum32(), s.Size)
		}
	}
	return timed, build
}

var libtestLine = regexp.MustCompile(`^test (.+?)(?: - should panic)? \.\.\. (ok|FAILED|ignored)(?:,[^<]*)?(?: <([\d.]+)s>)?\s*$`)
var timeSuffix = regexp.MustCompile(` <\d+\.\d+s>(\r?\n?)$`)

// libtestTimes copies libtest's output and takes the times out of it. A line that is not complete
// yet is shown at once, except for a tail that could be the start of a time.
func libtestTimes(r io.Reader, w io.Writer) (all []TestTime) {
	var line []byte
	sent := 0 // bytes of line already written
	flush := func(whole bool) {
		if !whole {
			end := len(line)
			if i := bytes.LastIndex(line[sent:], []byte(" <")); i >= 0 {
				end = sent + i
			} else if bytes.HasSuffix(line, []byte(" ")) {
				end--
			}
			if end > sent {
				_, _ = w.Write(line[sent:end])
				sent = end
			}
			return
		}
		if m := libtestLine.FindSubmatch(bytes.TrimRight(line, "\r\n")); m != nil {
			ms, _ := strconv.ParseFloat(string(m[3]), 64)
			st := map[string]string{"ok": "ok", "FAILED": "FAIL", "ignored": "ign"}[string(m[2])]
			all = append(all, TestTime{string(m[1]), round3(ms * 1000), st})
		}
		tail := timeSuffix.ReplaceAll(line, []byte("$1"))
		if len(tail) > sent {
			_, _ = w.Write(tail[sent:])
		}
		line, sent = line[:0], 0
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		for b := buf[:n]; len(b) > 0; {
			i := bytes.IndexByte(b, '\n')
			if i < 0 {
				line = append(line, b...)
				break
			}
			line = append(line, b[:i+1]...)
			flush(true)
			b = b[i+1:]
		}
		if err != nil {
			if len(line) > 0 {
				flush(true)
			}
			return all
		}
		if len(line) > sent {
			flush(false)
		}
	}
}

func isTerminal(fd int) bool {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return e == 0
}

// ---- Go ----

// goValueFlags take their value as the next argument.
var goValueFlags = map[string]bool{"-run": true, "-skip": true, "-count": true, "-timeout": true, "-p": true, "-parallel": true,
	"-cpu": true, "-tags": true, "-coverprofile": true, "-coverpkg": true, "-covermode": true, "-shuffle": true, "-ldflags": true,
	"-gcflags": true, "-mod": true, "-modfile": true, "-C": true, "-vet": true, "-outputdir": true, "-asmflags": true, "-overlay": true, "-pgo": true}

// goWantsTimes: only a plain `go test <packages>`. Without a package argument Go prints what a
// passing test wrote, and the flags below give output that is not the usual one.
func goWantsTimes(args []string) bool {
	if gf := os.Getenv("GOFLAGS"); strings.Contains(gf, "-json") || strings.Contains(gf, "-exec") {
		return false
	}
	pkg := false
	for i := indexOf(args, "test") + 1; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") {
			a = a[1:]
		}
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "-json", "-c", "-exec", "-bench", "-fuzz", "-list", "-n", "-x", "-o", "-args", "-h", "-help", "-work",
			"-cpuprofile", "-memprofile", "-blockprofile", "-mutexprofile", "-trace", "-benchmem":
			return false
		}
		if strings.HasPrefix(a, "-test.") {
			return false
		}
		if goValueFlags[a] {
			i++
			continue
		}
		pkg = pkg || !strings.HasPrefix(a, "-")
	}
	return pkg
}

// goJSONArgs puts -json right after the word test.
func goJSONArgs(args []string) []string {
	return slices.Insert(slices.Clone(args), indexOf(args, "test")+1, "-json")
}

type goEvent struct {
	Action, Package, Test, Output string
	Elapsed                       float64
}

type goPkg struct {
	lines  []goEvent
	failed map[string]bool
	times  []TestTime
}

// goTap turns the events of `go test -json` back into the plain output.
type goTap struct {
	r, w     *os.File
	done     chan struct{}
	verbose  bool
	failed   bool
	out, err io.Writer
	pkgs     map[string]*goPkg
	runs     []*TestRun
}

func newGoTap(verbose bool) *goTap {
	r, w, err := os.Pipe()
	if err != nil {
		return nil
	}
	return &goTap{r: r, w: w, done: make(chan struct{}), verbose: verbose, out: os.Stdout, err: os.Stderr, pkgs: map[string]*goPkg{}}
}

func (t *goTap) start() {
	t.w.Close()
	go func() { defer close(t.done); t.copy(t.r) }()
}

// finish waits for the output and saves one line per package under the command's id.
func (t *goTap) finish(id string) {
	waitOutput(t.done)
	select {
	case <-t.done:
		for _, r := range t.runs {
			r.Run = id
			r.save()
		}
	default: // still reading: leave the lines out rather than race for them
	}
}

func (t *goTap) copy(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			t.event(line)
		}
		if err != nil {
			for _, name := range sortedKeys(t.pkgs) { // go died before these ended
				t.print(t.pkgs[name], true)
				t.failed = true
			}
			if t.failed {
				_, _ = io.WriteString(t.out, "FAIL\n")
			}
			return
		}
	}
}

func sortedKeys(m map[string]*goPkg) []string {
	k := make([]string, 0, len(m))
	for n := range m {
		k = append(k, n)
	}
	slices.Sort(k)
	return k
}

func (t *goTap) event(line []byte) {
	var e goEvent
	if line[0] != '{' || json.Unmarshal(line, &e) != nil || e.Action == "" {
		_, _ = t.out.Write(line)
		return
	}
	switch e.Action {
	case "build-output":
		_, _ = io.WriteString(t.err, e.Output)
		return
	case "build-fail":
		return
	}
	p := t.pkgs[e.Package]
	if p == nil {
		p = &goPkg{failed: map[string]bool{}}
		t.pkgs[e.Package] = p
	}
	switch e.Action {
	case "output":
		if t.verbose {
			_, _ = io.WriteString(t.out, e.Output)
		}
		p.lines = append(p.lines, e)
	case "pass", "fail", "skip":
		if e.Test != "" {
			p.failed[e.Test] = e.Action == "fail"
			p.times = append(p.times, TestTime{e.Test, round3(e.Elapsed * 1000),
				map[string]string{"pass": "ok", "fail": "FAIL", "skip": "ign"}[e.Action]})
			return
		}
		delete(t.pkgs, e.Package)
		t.failed = t.failed || e.Action == "fail"
		if !t.verbose {
			t.print(p, e.Action == "fail")
		}
		run := &TestRun{Lang: "go", Unit: e.Package, WallS: e.Elapsed, Exit: map[bool]int{true: 1}[e.Action == "fail"],
			Start: time.Now().Add(-time.Duration(e.Elapsed * float64(time.Second))).UTC().Format(time.RFC3339Nano)}
		for _, l := range p.lines {
			run.Cached = run.Cached || (l.Test == "" && strings.Contains(l.Output, "\t(cached)"))
		}
		run.add(p.times)
		t.runs = append(t.runs, run)
	}
}

// print writes what `go test` prints for a package without -v: the result line, and for a failed
// package what its failed tests wrote, then their tree of results with the logs, then the rest.
func (t *goTap) print(p *goPkg, failed bool) {
	put := func(s string) { _, _ = io.WriteString(t.out, s) }
	last := -1 // the last line that belongs to a test
	for i, e := range p.lines {
		if e.Test != "" {
			last = i
		}
	}
	frame, logs := map[string]string{}, map[string][]string{}
	var order, after []string
	for i, e := range p.lines {
		o := e.Output
		if !failed {
			if e.Test == "" && (strings.HasPrefix(o, "ok  \t") || strings.HasPrefix(o, "?   \t") || strings.HasPrefix(o, "\t")) {
				put(o)
			}
			continue
		}
		bad, ended := p.failed[e.Test]
		bare := strings.TrimLeft(o, " ")
		switch {
		case strings.HasPrefix(o, "=== "), e.Test == "" && i > last, e.Test != "" && ended && !bad:
		case e.Test != "" && strings.HasPrefix(bare, "--- "):
			frame[e.Test] = bare
			order = append(order, e.Test)
		case ended && strings.HasPrefix(o, "    "):
			logs[e.Test] = append(logs[e.Test], o)
		case e.Test != "" && frame[e.Test] != "": // a panic comes after the result it caused
			after = append(after, o)
		default:
			put(o)
		}
	}
	if !failed {
		return
	}
	var walk func(name string)
	walk = func(name string) {
		pad := strings.Repeat("    ", strings.Count(name, "/"))
		put(pad + frame[name])
		for _, l := range logs[name] {
			put(pad + l)
		}
		for _, sub := range order {
			if i := strings.LastIndexByte(sub, '/'); i >= 0 && sub[:i] == name {
				walk(sub)
			}
		}
	}
	for _, name := range order {
		if i := strings.LastIndexByte(name, '/'); i < 0 || frame[name[:i]] == "" {
			walk(name)
		}
	}
	for _, o := range after {
		put(o)
	}
	for _, e := range p.lines[last+1:] {
		put(e.Output)
	}
}
