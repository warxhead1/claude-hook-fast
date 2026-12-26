package buildtrace

// Admission for heavy jobs. Before the shim starts a headless Blender, it predicts
// the job's peak from the spool and waits until the box has the memory and a free
// place among the heavy jobs. Browsers and the balance lab join the same line with
// `buildtrace hold` (hold.go). Builds are counted and never wait. The gate never
// refuses a job, and every fault here (error, panic, hang, broken state) starts the
// tool at once. What a job may grow to is the cap's business (cap.go).

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	mib = int64(1 << 20)

	smallPeak   = 1024 * mib // a job predicted under this starts at once
	unknownPeak = 3072 * mib // a job with no history counts as this

	// Heavy jobs at once. Measured over three hours on 2026-12-23: with one to five
	// of them, jobs waited on memory 8 to 22 % of the time, with eight or more 38 %.
	defaultJobs = 6
	// Jobs that are not builds always get this many places, so compiles never shut
	// them out.
	freePlaces = 2
	kindBuild  = "build"
	// A page script can stay up for hours after it closed its browser. From this age
	// on, a holder with under an eighth of what it booked counts for nothing, until
	// it grows again.
	settled   = 5 * time.Minute
	idleShare = 8
	// A page script that closed its last browser keeps its place this long, so one
	// that goes on with the next browser does not stand in line again.
	reopens = 5 * time.Second

	historyRuns  = 10       // prediction is the largest peak of this many recent runs
	historyFiles = 7        // days of spool searched
	historyBytes = 16 << 20 // most spool read for one prediction

	admittedEnv      = "BUILDTRACE_ADMITTED" // holder pid, set on every job this gate starts
	forgeAdmittedEnv = "FORGE_ADMITTED"      // the game repo's admit.py, same meaning
)

// AdmitRecord is what the gate did for one run.
type AdmitRecord struct {
	PredictedMB int64   `json:"predicted_mb"`
	WaitS       float64 `json:"wait_s"`
	Outcome     string  `json:"outcome"` // small, fits, waited, alone, timeout, full, late, forge, gpu, inside, held, off, fault
	Fault       string  `json:"fault,omitempty"`
}

type admitConfig struct {
	dir      string        // state directory
	reserve  int64         // MemAvailable kept free on top of the predicted peaks
	limit    int64         // most that admitted jobs may hold together; 0 means no such cap
	maxWait  time.Duration // then the job starts anyway, one at a time
	gap      time.Duration // longest that one such start holds back the next
	idle     time.Duration // wait when nothing admitted runs, so waiting frees nothing
	patience time.Duration // a waiter older than this holds its memory against later ones
	poll     time.Duration
	lockWait time.Duration
	jobs     int  // heavy jobs at once, builds included; 0 means no such cap
	hard     bool // maxWait ends the wait in any case, not in turn
}

func envDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil && d > 0 {
		return d
	}
	return def
}

func envMB(name string, def int64) int64 {
	if n, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil && n >= 0 {
		return n * mib
	}
	return def
}

// jobsLimit reads BUILDTRACE_ADMIT_JOBS, else the file `jobs` in the state
// directory, so the number can change while sessions run.
func jobsLimit(dir string) int {
	if n, err := strconv.Atoi(os.Getenv("BUILDTRACE_ADMIT_JOBS")); err == nil && n >= 0 {
		return n
	}
	if b, err := readSmall(filepath.Join(dir, "jobs")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n >= 0 {
			return n
		}
	}
	return defaultJobs
}

func loadAdmitConfig() admitConfig {
	dir := filepath.Join(filepath.Dir(spoolDir()), "admit")
	return admitConfig{
		dir:      dir,
		jobs:     jobsLimit(dir),
		reserve:  envMB("BUILDTRACE_ADMIT_RESERVE_MB", 4096*mib),
		limit:    envMB("BUILDTRACE_ADMIT_LIMIT_MB", 0),
		maxWait:  envDuration("BUILDTRACE_ADMIT_MAX_WAIT", 15*time.Minute),
		gap:      envDuration("BUILDTRACE_ADMIT_GAP", time.Minute),
		idle:     envDuration("BUILDTRACE_ADMIT_IDLE", 30*time.Second),
		patience: envDuration("BUILDTRACE_ADMIT_PATIENCE", 2*time.Minute),
		poll:     envDuration("BUILDTRACE_ADMIT_POLL", 3*time.Second),
		// Long, because on a swapping box a lock holder can stall for seconds,
		// and giving up starts a heavy job exactly when memory is short.
		lockWait: 20 * time.Second,
	}
}

// admitDisabled reports the off switches: BUILDTRACE_ADMIT_OFF=1 or an
// `admit-off` file beside the spool.
func admitDisabled() bool {
	if os.Getenv("BUILDTRACE_ADMIT_OFF") == "1" {
		return true
	}
	_, err := os.Stat(filepath.Join(filepath.Dir(spoolDir()), "admit-off"))
	return err == nil
}

// headlessBlender: interactive Blender always passes. Args after "--" belong to the script.
func headlessBlender(real string, args []string) bool {
	if n := filepath.Base(real); n != "blender" && n != "blender-lts" {
		return false
	}
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-b", "--background":
			return true
		}
	}
	return false
}

// procView is what the gate reads from the machine; tests fake it.
type procView interface {
	available() (int64, error)
	// start is the pid's start time, or 0 when it is not running.
	start(pid int) uint64
	// treeRSS maps each root to the resident bytes of it and its descendants.
	treeRSS(roots []int) map[int]int64
}

type ticket struct {
	Pid   int    `json:"pid"`
	Start uint64 `json:"start"` // guards against a reused pid
	Need  int64  `json:"need"`
	Verb  string `json:"verb"`
	Kind  string `json:"kind,omitempty"` // blender when empty
	Since int64  `json:"since"`          // unix ms
	Seen  int64  `json:"seen,omitempty"` // last poll, unix ms
	// Closed is when a page script closed its last browser, in unix ms.
	Closed int64 `json:"closed,omitempty"`
}

// left: its last browser closed a while ago, so the script holds nothing.
func (t ticket) left(now time.Time) bool {
	return t.Closed != 0 && now.Sub(time.UnixMilli(t.Closed)) > reopens
}

type admitState struct {
	Running []ticket `json:"running"`
	Queue   []ticket `json:"queue"` // arrival order
	// Forced is the last job started without a place or at maxWait, with Since as its start.
	Forced *ticket `json:"forced,omitempty"`
}

// staleAfter drops a waiter's claim when it stopped polling (frozen or hung).
const staleAfter = time.Minute

func (s *admitState) prune(v procView) {
	dead := func(t ticket) bool { return v.start(t.Pid) != t.Start || t.Start == 0 }
	s.Running = slices.DeleteFunc(s.Running, dead)
	s.Queue = slices.DeleteFunc(s.Queue, dead)
	if s.Forced != nil && dead(*s.Forced) {
		s.Forced = nil
	}
}

func (s *admitState) drop(pid int) {
	mine := func(t ticket) bool { return t.Pid == pid }
	s.Running = slices.DeleteFunc(s.Running, mine)
	s.Queue = slices.DeleteFunc(s.Queue, mine)
	if s.Forced != nil && s.Forced.Pid == pid {
		s.Forced = nil
	}
}

type verdict struct {
	ok           bool
	free         int64 // room for this job after running jobs, reserve and earlier waiters
	place, total int
	head         bool // no live waiter is ahead
	full         bool // the memory is there, but every place is taken
	rss          map[int]int64
}

// decide says whether the queued job `me` may start now. Earlier waiters keep
// their claim if they fit now, or if they have waited past patience; a small job
// passes a large one until then. Call after prune.
func decide(s *admitState, me int, avail int64, v procView, now time.Time, c admitConfig) verdict {
	roots := make([]int, len(s.Running))
	for i, t := range s.Running {
		roots[i] = t.Pid
	}
	rss := map[int]int64{}
	if len(roots) > 0 {
		rss = v.treeRSS(roots)
	}
	running := make([]ticket, 0, len(s.Running))
	for _, t := range s.Running {
		if t.left(now) {
			continue
		}
		if t.Kind == kindBuild || rss[t.Pid] >= t.Need/idleShare || now.Sub(time.UnixMilli(t.Since)) < settled {
			running = append(running, t)
		}
	}
	var pending, held int64
	for _, t := range running {
		// A job that has not reached its peak yet still owns the difference.
		pending += max(0, t.Need-rss[t.Pid])
		held += max(t.Need, rss[t.Pid])
	}
	free := avail - pending - c.reserve
	if c.limit > 0 {
		free = min(free, c.limit-held)
	}
	places := len(s.Queue) // no cap
	if c.jobs > 0 {
		builds := 0
		for _, t := range running {
			if t.Kind == kindBuild {
				builds++
			}
		}
		places = max(c.jobs-len(running), freePlaces-(len(running)-builds))
	}
	out := verdict{total: len(s.Queue), place: len(s.Queue), head: true, rss: rss}
	for i, t := range s.Queue {
		if t.Pid == me {
			out.place, out.free = i+1, free
			out.ok = t.Need <= free && places > 0
			out.full = t.Need <= free && places <= 0
			return out
		}
		if now.Sub(time.UnixMilli(t.Seen)) > staleAfter {
			continue
		}
		out.head = false
		if t.Need <= free || now.Sub(time.UnixMilli(t.Since)) >= c.patience {
			free -= t.Need
			places--
		}
	}
	return out // not queued: not admitted
}

// withState runs fn on the state under an exclusive lock and saves it. The lock
// is never waited on forever, and a broken state file is removed and reported.
func withState(c admitConfig, v procView, fn func(*admitState)) error {
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(c.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close() // closing releases the flock
	for deadline := time.Now().Add(c.lockWait); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("state lock: %w", err)
		}
	}
	path := filepath.Join(c.dir, "state.json")
	var s admitState
	b, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(b, &s); err != nil {
			_ = os.Remove(path) // the next job starts from a clean state
			return fmt.Errorf("broken state file: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.prune(v)
	fn(&s)
	if b, err = json.Marshal(s); err != nil {
		return err
	}
	return overwrite(path, b)
}

// overwrite writes in place under the caller's lock. A rename or a truncate to
// zero makes ext4 flush the file, which took hundreds of ms on this busy disk.
// A writer that dies halfway leaves a broken file, which fails open once.
func overwrite(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Truncate(int64(len(b)))
}

type gate struct {
	cfg   admitConfig
	view  procView
	pid   int
	kind  string // blender when empty
	now   func() time.Time
	sleep func(time.Duration)
	say   func(string)
	beat  func() // tells the watchdog the gate is alive
}

// wait blocks until the job is admitted or maxWait passes, and leaves a
// reservation in the state. An error means "start now".
func (g *gate) wait(need int64, verb string) (rec AdmitRecord, err error) {
	rec = AdmitRecord{PredictedMB: need / mib}
	t0 := g.now()
	said := false
	me := ticket{Pid: g.pid, Start: g.view.start(g.pid), Need: need, Verb: verb, Kind: g.kind, Since: t0.UnixMilli()}
	if me.Start == 0 {
		return rec, errors.New("cannot read own start time")
	}
	for {
		g.beat()
		if g.view.start(g.pid) != me.Start {
			return rec, errors.New("the job ended while it waited")
		}
		avail, err := g.view.available()
		if err != nil {
			return rec, err
		}
		var d verdict
		var running int
		now := g.now()
		waited := now.Sub(t0)
		start := "" // why the job may start now
		err = withState(g.cfg, g.view, func(s *admitState) {
			me.Seen = now.UnixMilli()
			if i := slices.IndexFunc(s.Queue, func(t ticket) bool { return t.Pid == g.pid }); i >= 0 {
				s.Queue[i] = me
			} else {
				s.Queue = append(s.Queue, me)
			}
			d = decide(s, g.pid, avail, g.view, now, g.cfg)
			running = len(s.Running)
			switch {
			case d.ok:
				start = "waited"
			case d.head && running == 0 && waited >= g.cfg.idle:
				start = "alone" // nothing of ours will free any memory
			case g.cfg.hard && waited >= g.cfg.maxWait:
				start = "late"
			case d.head && waited >= g.cfg.maxWait && forcedSettled(s.Forced, d.rss, now, g.cfg.gap):
				start = "timeout"
			case d.head && d.full && waited >= g.cfg.patience && forcedSettled(s.Forced, d.rss, now, g.cfg.gap):
				// Page scripts with a short time limit start without a place, so on a
				// busy day none may come free. The memory is there: start, one at a time.
				start = "full"
			}
			if start != "" {
				s.drop(g.pid)
				s.Running = append(s.Running, me)
			}
			if start == "timeout" || start == "full" {
				forced := me
				forced.Since = now.UnixMilli()
				s.Forced = &forced
			}
		})
		if err != nil {
			return rec, err
		}
		rec.WaitS = round3(waited.Seconds())
		switch {
		case start == "waited" && !said:
			rec.Outcome = "fits"
			return rec, nil
		case start != "":
			rec.Outcome = start
			return rec, nil
		}
		if !said {
			said = true
			why := "for memory"
			if d.full {
				why = "its turn"
			}
			g.say(fmt.Sprintf("buildtrace: %s waits %s: needs %.1f GB, %.1f GB free (%d running, reserve %.1f GB), place %d of %d, starts after %s at the latest\n",
				cmp.Or(g.kind, "blender"), why, gb(need), gb(max(0, d.free)), running, gb(g.cfg.reserve), d.place, d.total, g.cfg.maxWait))
		}
		nap := g.cfg.poll
		if left := g.cfg.maxWait - waited; left > 0 {
			nap = min(nap, left)
		}
		g.sleep(nap)
	}
}

// forcedSettled: the last job started at maxWait has grown to its predicted
// peak (so MemAvailable now shows it), ended, or had gap to do either.
func forcedSettled(f *ticket, rss map[int]int64, now time.Time, gap time.Duration) bool {
	return f == nil || rss[f.Pid] >= f.Need || now.Sub(time.UnixMilli(f.Since)) >= gap
}

// reserve records a job that starts without waiting, so later ones count it.
func (g *gate) reserve(need int64, verb string) error {
	me := ticket{Pid: g.pid, Start: g.view.start(g.pid), Need: need, Verb: verb, Kind: g.kind, Since: g.now().UnixMilli()}
	return withState(g.cfg, g.view, func(s *admitState) {
		s.drop(g.pid)
		s.Running = append(s.Running, me)
	})
}

func gb(n int64) float64 { return float64(n) / float64(1<<30) }

// insideAdmitted: the variable names a live holder that started us.
func insideAdmitted(v procView, value string, self int) bool {
	pid, err := strconv.Atoi(value)
	return err == nil && pid > 1 && pid != self && v.start(pid) != 0
}

// admit is the gate as the shim calls it. It returns nil when the gate does not
// apply, and a release func to call when the tool exits.
func admit(real string, args []string, verb, dir string) (rec *AdmitRecord, release func()) {
	release = func() {}
	defer func() {
		if r := recover(); r != nil {
			rec = &AdmitRecord{Outcome: "fault", Fault: fmt.Sprint(r)}
		}
	}()
	if !headlessBlender(real, args) || admitDisabled() {
		return nil, release
	}
	view := linuxProcs{}
	pid := os.Getpid()
	if insideAdmitted(view, os.Getenv(admittedEnv), pid) {
		return nil, release
	}
	cfg := loadAdmitConfig()
	forge := insideAdmitted(view, os.Getenv(forgeAdmittedEnv), pid)
	g := &gate{cfg: cfg, view: view, pid: pid, now: time.Now, sleep: time.Sleep, say: sayStderr}
	rec, held := watch(cfg.lockWait+10*time.Second+cfg.poll, func(beat func()) (AdmitRecord, bool) {
		g.beat = beat
		testHook("admit")
		need, known := predictPeak(spoolDir(), verb, projectOf(dir))
		if !known {
			need = unknownPeak
		}
		if most := capLimit(); most > 0 {
			need = min(need, most) // the cap stops it there, whatever an older run took
		}
		r := AdmitRecord{PredictedMB: need / mib}
		var err error
		switch {
		case need < smallPeak:
			r.Outcome = "small"
			return r, false
		case forge: // the forge already admitted it: count it, never hold it
			r.Outcome = "forge"
			err = g.reserve(need, verb)
		case view.cardHeld(os.Getppid()):
			// Holding it would make everyone behind the card wait for memory too.
			r.Outcome = "gpu"
			err = g.reserve(need, verb)
		default:
			r, err = g.wait(need, verb)
		}
		if err != nil {
			r.Outcome, r.Fault = "fault", err.Error()
			return r, false
		}
		return r, true
	})
	// Also for a small or faulted job: whatever it starts must never wait.
	_ = os.Setenv(admittedEnv, strconv.Itoa(pid))
	if held {
		release = func() {
			defer func() { _ = recover() }()
			short := cfg
			short.lockWait = 500 * time.Millisecond // a leftover entry is pruned by the next job
			_ = withState(short, view, func(s *admitState) { s.drop(pid) })
		}
	}
	return rec, release
}

// watch runs the gate on its own goroutine, so that a panic or a hang in it
// (a stuck read, a loop) starts the tool instead of holding it.
func watch(silence time.Duration, run func(beat func()) (AdmitRecord, bool)) (*AdmitRecord, bool) {
	type result struct {
		rec  AdmitRecord
		held bool
	}
	beats := make(chan struct{}, 1)
	done := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- result{rec: AdmitRecord{Outcome: "fault", Fault: fmt.Sprint(r)}}
			}
		}()
		rec, held := run(func() {
			select {
			case beats <- struct{}{}:
			default:
			}
		})
		done <- result{rec, held}
	}()
	timer := time.NewTimer(silence)
	defer timer.Stop()
	for {
		select {
		case r := <-done:
			return &r.rec, r.held
		case <-beats:
			timer.Reset(silence)
		case <-timer.C:
			return &AdmitRecord{Outcome: "fault", Fault: "gate hung"}, false
		}
	}
}

// sayStderr writes one line. A closed stderr must not kill the shim with SIGPIPE
// before the tool starts.
func sayStderr(line string) {
	if !signal.Ignored(syscall.SIGPIPE) {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGPIPE)
		defer signal.Reset(syscall.SIGPIPE)
	}
	_, _ = syscall.Write(2, []byte(line))
}

// projectOf is the key a run's history is grouped by: the repo, else the directory.
func projectOf(dir string) string {
	cwd, _ := syscall.Getwd()
	if dir == "" {
		dir = cwd
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	if g := gitIdentity(dir); g != nil {
		return g.Repo
	}
	return cwd
}

// predictPeak is the largest peak RSS of the last historyRuns Blender runs with
// the same verb (it names the script) and project, read newest first.
func predictPeak(spool, verb, project string) (peak int64, known bool) {
	quoted, err := json.Marshal(verb)
	if err != nil {
		return 0, false
	}
	needle := append([]byte(`"verb":`), quoted...)
	found, budget := 0, int64(historyBytes)
	one := func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"tool":"blender`)) {
			return false
		}
		var r Record
		if json.Unmarshal(line, &r) != nil || r.Verb != verb {
			return false
		}
		p := r.Cwd
		if r.Git != nil {
			p = r.Git.Repo
		}
		// A run that failed small probably died before it loaded anything.
		if p != project || r.MaxRSSKB <= 0 || (r.Exit != 0 && r.MaxRSSKB*1024 < smallPeak) {
			return false
		}
		peak = max(peak, r.MaxRSSKB*1024)
		found++
		return found >= historyRuns
	}
	files := spoolFiles(spool)
	for i := len(files) - 1; i >= 0 && i >= len(files)-historyFiles && budget > 0; i-- {
		if matchesBackwards(files[i], needle, &budget, one) {
			break
		}
	}
	return peak, found > 0
}

// matchesBackwards feeds fn the lines of a file that hold needle, last first,
// until fn returns true or the byte budget is spent. It jumps between matches
// with bytes.Index, which is many times faster than splitting every line.
func matchesBackwards(path string, needle []byte, budget *int64, fn func([]byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	off, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	// One buffer throughout: fresh ones each chunk made the collector run.
	buf := make([]byte, 0, 256<<10+16<<10)
	var tail []byte // the end of a line that begins in the chunk before
	for off > 0 && *budget > 0 {
		n := min(256<<10, off)
		off -= n
		*budget -= n
		buf = slices.Grow(buf[:0], int(n)+len(tail))[:n]
		if _, err := f.ReadAt(buf, off); err != nil {
			return false
		}
		buf = append(buf, tail...)
		first := 0
		if off > 0 {
			if first = bytes.IndexByte(buf, '\n') + 1; first == 0 {
				tail = append(tail[:0], buf...)
				continue
			}
		}
		tail = append(tail[:0], buf[:first]...)
		var lines [][]byte
		for at := first; ; {
			i := bytes.Index(buf[at:], needle)
			if i < 0 {
				break
			}
			i += at
			start := bytes.LastIndexByte(buf[:i], '\n') + 1
			end := bytes.IndexByte(buf[i:], '\n')
			if end < 0 {
				break // a record still being written
			}
			lines = append(lines, buf[start:i+end])
			at = i + end
		}
		for _, line := range slices.Backward(lines) {
			if fn(line) {
				return true
			}
		}
	}
	return false
}

// linuxProcs reads the real machine.
type linuxProcs struct{}

func (linuxProcs) available() (int64, error) {
	b, err := readSmall("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	_, rest, ok := strings.Cut(string(b), "MemAvailable:")
	if f := strings.Fields(rest); ok && len(f) > 0 {
		kb, err := strconv.ParseInt(f[0], 10, 64)
		return kb * 1024, err
	}
	return 0, errors.New("no MemAvailable in /proc/meminfo")
}

// statFields are the fields of /proc/<pid>/stat after the command name.
func statFields(pid int) []string {
	b, err := readSmall("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 22 {
		return nil
	}
	return f
}

func (linuxProcs) start(pid int) uint64 {
	f := statFields(pid)
	if f == nil || f[0] == "Z" || f[0] == "X" {
		return 0
	}
	n, _ := strconv.ParseUint(f[19], 10, 64)
	return n
}

// treeRSS walks only the roots' own trees: statting every process on a busy box
// took tens of ms under the state lock. Pages of files are left out: the ten
// processes of a browser map the same 200 MB, and MemAvailable still counts them.
func (linuxProcs) treeRSS(roots []int) map[int]int64 {
	page := int64(os.Getpagesize())
	out := make(map[int]int64, len(roots))
	for _, root := range roots {
		var total int64
		walkTree(root, func(pid int, _ []string) {
			b, _ := readSmall("/proc/" + strconv.Itoa(pid) + "/statm")
			if f := strings.Fields(string(b)); len(f) > 2 {
				resident, _ := strconv.ParseInt(f[1], 10, 64)
				shared, _ := strconv.ParseInt(f[2], 10, 64)
				total += (resident - shared) * page
			}
		})
		out[root] = total
	}
	return out
}

// cardHeld reports whether pid or an ancestor holds a flock on the graphics-card
// lock: a file named gpu.lock, or $GPU_LOCK. The game repo's gpu_guard.py marks
// its child in no way, so the lock itself is read, from /proc/<pid>/fdinfo.
func (linuxProcs) cardHeld(pid int) bool {
	named := os.Getenv("GPU_LOCK")
	if real, err := filepath.EvalSymlinks(named); err == nil {
		named = real
	}
	for hops := 0; hops < 32 && pid > 1; hops++ {
		proc := "/proc/" + strconv.Itoa(pid)
		if d, err := os.Open(proc + "/fd"); err == nil {
			fds, _ := d.Readdirnames(-1)
			d.Close()
			for _, fd := range fds {
				target, err := os.Readlink(proc + "/fd/" + fd)
				if err != nil || (filepath.Base(target) != "gpu.lock" && target != named) {
					continue
				}
				// A "lock:" line is a lock held; one merely waited for has none.
				if info, err := readSmall(proc + "/fdinfo/" + fd); err == nil && bytes.Contains(info, []byte("FLOCK")) {
					return true
				}
			}
		}
		f := statFields(pid)
		if f == nil {
			return false
		}
		pid, _ = strconv.Atoi(f[1])
	}
	return false
}
