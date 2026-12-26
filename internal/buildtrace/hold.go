package buildtrace

// `buildtrace hold` puts a job that is already running into the line of heavy
// jobs: a page script before it opens a browser, the balance lab before it plays.
// The place belongs to --pid and is free again when that process ends, or some
// seconds after `--end`, which a page script sends when it closes its last browser.
// It always exits 0, because a job must never fail over its place in a line.
//
// A page script waits as long as its time limit allows. When too many browsers run,
// each one only gets slower: on 2026-12-25 the graphics chip worked 36 s of a minute
// with three to six page scripts at once, and 25 to 30 s with seven to thirteen.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type holdLine struct {
	TS   string `json:"ts"`
	Tool string `json:"tool"`
	Verb string `json:"verb,omitempty"`
	Pid  int    `json:"pid"`
	// Script is the file that runs, the key under which its last runs are found.
	Script string  `json:"script,omitempty"`
	PeakMB int64   `json:"peak_mb,omitempty"`
	RanS   float64 `json:"ran_s,omitempty"`
	AdmitRecord
}

const (
	outcomeDone = "done"     // the line of a finished run, with what it took
	unknownPage = 2700 * mib // the middle page script held this much on 2026-12-25
	pastRunsMax = 5
)

func holdsPath() string { return filepath.Join(filepath.Dir(spoolDir()), "admit", "holds.jsonl") }

type holdJob struct {
	pid                int
	tool, verb, script string
	need               int64 // what the caller says it takes; 0 when it does not know
	maxWait            time.Duration
}

func cmdHold(args []string) int {
	j := holdJob{tool: "job", maxWait: 30 * time.Second}
	end, ran := false, 0.0
	for len(args) > 0 {
		if args[0] == "--end" {
			end, args = true, args[1:]
			continue
		}
		if len(args) == 1 {
			break
		}
		switch v := args[1]; args[0] {
		case "--pid":
			j.pid, _ = strconv.Atoi(v)
		case "--tool":
			j.tool = v
		case "--verb":
			j.verb = v
		case "--script":
			j.script = v
		case "--ran":
			ran, _ = strconv.ParseFloat(v, 64)
		case "--need-mb":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				j.need = n * mib
			}
		case "--max-wait":
			if d, err := time.ParseDuration(v); err == nil && d >= 0 {
				j.maxWait = d
			}
		default:
			fmt.Fprintf(os.Stderr, "buildtrace hold: unknown flag %s\n", args[0])
			return 0
		}
		args = args[2:]
	}
	line := holdLine{TS: time.Now().UTC().Format(time.RFC3339), Tool: j.tool, Verb: j.verb, Pid: j.pid, Script: j.script, AdmitRecord: AdmitRecord{Outcome: "off"}}
	if j.pid > 1 && !admitDisabled() {
		if end {
			line.Outcome, line.PeakMB, line.RanS = outcomeDone, endHold(linuxProcs{}, j.pid)/mib, ran
		} else {
			line.AdmitRecord = holdFor(linuxProcs{}, j)
		}
	}
	b, _ := json.Marshal(line)
	fmt.Println(string(b))
	logHold(b)
	return 0
}

func holdFor(view linuxProcs, j holdJob) AdmitRecord {
	if insideAdmitted(view, os.Getenv(admittedEnv), j.pid) {
		return AdmitRecord{Outcome: "inside"} // its parent already has a place
	}
	peak, longest, known := pastRuns(holdsPath(), j.script)
	need := max(j.need, peak)
	if need == 0 {
		need = 1024 * mib
		if j.tool == "browser" {
			need = unknownPage
		}
	}
	if need < smallPeak {
		return AdmitRecord{PredictedMB: need / mib, Outcome: "small"} // no place in the line would help anybody
	}
	cfg := loadAdmitConfig()
	cfg.maxWait, cfg.hard = j.maxWait, true
	if limit, left, ok := view.timeLimit(j.pid); ok {
		run := limit / 2
		if known {
			run = max(20*time.Second, longest*3/2)
		}
		cfg.maxWait = max(0, min(cfg.maxWait, left-run))
	}
	g := &gate{cfg: cfg, view: view, pid: j.pid, kind: j.tool, now: time.Now, sleep: time.Sleep, say: sayStderr}
	rec, _ := watch(cfg.lockWait+10*time.Second+cfg.poll, func(beat func()) (AdmitRecord, bool) {
		g.beat = beat
		r := AdmitRecord{PredictedMB: need / mib}
		var err error
		switch held, e := g.holds(); {
		case e != nil:
			err = e
		case held:
			r.Outcome = "held"
		case view.cardHeld(j.pid):
			r.Outcome = "gpu"
			err = g.reserve(need, j.verb)
		default:
			r, err = g.wait(need, j.verb)
		}
		if err != nil {
			r.Outcome, r.Fault = "fault", err.Error()
		}
		return r, true
	})
	return *rec
}

// endHold marks the last browser of the pid as closed and returns the most memory
// that its processes held. Call it while the browser still runs.
func endHold(view linuxProcs, pid int) (peak int64) {
	walkTree(pid, func(p int, _ []string) {
		b, _ := os.ReadFile("/proc/" + strconv.Itoa(p) + "/status")
		kb := func(key string) int64 {
			_, rest, _ := strings.Cut(string(b), "\n"+key+":")
			f := strings.Fields(rest)
			if len(f) == 0 {
				return 0
			}
			n, _ := strconv.ParseInt(f[0], 10, 64)
			return n
		}
		peak += max(0, kb("VmHWM")-kb("RssFile")) * 1024
	})
	_ = withState(loadAdmitConfig(), view, func(s *admitState) {
		for i := range s.Running {
			if s.Running[i].Pid == pid {
				s.Running[i].Closed = time.Now().UnixMilli()
			}
		}
	})
	return peak
}

// pastRuns is the most that the last runs of this script file took.
func pastRuns(path, script string) (peak int64, longest time.Duration, known bool) {
	if script == "" {
		return 0, 0, false
	}
	quoted, err := json.Marshal(script)
	if err != nil {
		return 0, 0, false
	}
	n, budget := 0, int64(historyBytes)
	matchesBackwards(path, append([]byte(`"script":`), quoted...), &budget, func(line []byte) bool {
		var h holdLine
		if json.Unmarshal(line, &h) != nil || h.Outcome != outcomeDone || h.PeakMB <= 0 {
			return false
		}
		peak = max(peak, h.PeakMB*mib)
		longest = max(longest, time.Duration(h.RanS*float64(time.Second)))
		n++
		return n >= pastRunsMax
	})
	return peak, longest, n > 0
}

// timeLimit finds the `timeout` command that the pid runs under, the one that ends
// first: its whole limit, and what is left of it.
func (linuxProcs) timeLimit(pid int) (limit, left time.Duration, ok bool) {
	b, err := readSmall("/proc/uptime")
	up, _, _ := strings.Cut(string(b), " ")
	now, err2 := strconv.ParseFloat(up, 64)
	if err != nil || err2 != nil {
		return 0, 0, false
	}
	for hops := 0; hops < 32 && pid > 1; hops++ {
		f := statFields(pid)
		if f == nil {
			break
		}
		if line, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil {
			args := strings.Split(strings.TrimSuffix(string(line), "\x00"), "\x00")
			if d := timeoutArg(args); d > 0 {
				ticks, _ := strconv.ParseFloat(f[19], 64) // 100 a second on every Linux that Go runs on
				rest := d - time.Duration((now-ticks/100)*float64(time.Second))
				if !ok || rest < left {
					limit, left, ok = d, rest, true
				}
			}
		}
		pid, _ = strconv.Atoi(f[1])
	}
	return limit, left, ok
}

// timeoutArg is the duration in a `timeout` command line, or 0.
func timeoutArg(args []string) time.Duration {
	if filepath.Base(args[0]) != "timeout" {
		return 0
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "-k" || a == "-s" || a == "--kill-after" || a == "--signal" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		unit := time.Second
		if n := len(a) - 1; n > 0 {
			if u, ok := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}[a[n]]; ok {
				unit, a = u, a[:n]
			}
		}
		n, _ := strconv.ParseFloat(a, 64)
		return time.Duration(n * float64(unit))
	}
	return 0
}

// holds reports whether the pid already has a place. A script that closed its
// browser and soon opens the next one keeps it; later, it stands in line again.
func (g *gate) holds() (held bool, err error) {
	if g.view.start(g.pid) == 0 {
		return false, errors.New("no such process")
	}
	err = withState(g.cfg, g.view, func(s *admitState) {
		s.Running = slices.DeleteFunc(s.Running, func(t ticket) bool { return t.Pid == g.pid && t.left(g.now()) })
		for i := range s.Running {
			if s.Running[i].Pid == g.pid {
				held, s.Running[i].Closed = true, 0
			}
		}
	})
	return held, err
}

func logHold(line []byte) {
	f, err := os.OpenFile(holdsPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

const countedEnv = "BUILDTRACE_COUNTED" // set on a counted build, so what it starts is not counted again

// countBuild adds a compile or a test run to the running heavy jobs. It never
// waits for a place, and it gives up on a busy state file at once.
func countBuild(tool, verb string) (release func()) {
	release = func() {}
	defer func() { _ = recover() }()
	heavy := map[string]bool{"build": true, "b": true, "test": true, "t": true, "check": true, "c": true, "clippy": true,
		"vet": true, "install": true, "nextest": true, "rustc": true, "bench": true}
	if (tool != "cargo" && tool != "go") || !heavy[verb] || os.Getenv(countedEnv) != "" || admitDisabled() {
		return release
	}
	cfg := loadAdmitConfig()
	cfg.lockWait = 200 * time.Millisecond
	g := &gate{cfg: cfg, view: linuxProcs{}, pid: os.Getpid(), kind: kindBuild, now: time.Now}
	if g.reserve(0, tool+" "+verb) != nil {
		return release
	}
	_ = os.Setenv(countedEnv, "1")
	return func() {
		defer func() { _ = recover() }()
		_ = withState(cfg, g.view, func(s *admitState) { s.drop(g.pid) })
	}
}
