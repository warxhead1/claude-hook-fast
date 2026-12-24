package buildtrace

// `buildtrace hold` puts a job that is already running into the line of heavy
// jobs: a page script before it opens a browser, the balance lab before it plays.
// The place belongs to --pid and is free again when that process ends. It always
// exits 0, because a job must never fail over its place in a line.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type holdLine struct {
	TS   string `json:"ts"`
	Tool string `json:"tool"`
	Verb string `json:"verb,omitempty"`
	Pid  int    `json:"pid"`
	AdmitRecord
}

func cmdHold(args []string) int {
	pid, need, tool, verb, maxWait := 0, int64(1024), "job", "", 30*time.Second
	for ; len(args) > 1; args = args[2:] {
		switch v := args[1]; args[0] {
		case "--pid":
			pid, _ = strconv.Atoi(v)
		case "--tool":
			tool = v
		case "--verb":
			verb = v
		case "--need-mb":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				need = n
			}
		case "--max-wait":
			if d, err := time.ParseDuration(v); err == nil && d >= 0 {
				maxWait = d
			}
		default:
			fmt.Fprintf(os.Stderr, "buildtrace hold: unknown flag %s\n", args[0])
			return 0
		}
	}
	rec := AdmitRecord{Outcome: "off"}
	if pid > 1 && !admitDisabled() {
		rec = holdFor(linuxProcs{}, pid, tool, verb, need*mib, maxWait)
	}
	line, _ := json.Marshal(holdLine{time.Now().UTC().Format(time.RFC3339), tool, verb, pid, rec})
	fmt.Println(string(line))
	logHold(line)
	return 0
}

func holdFor(view linuxProcs, pid int, tool, verb string, need int64, maxWait time.Duration) AdmitRecord {
	if insideAdmitted(view, os.Getenv(admittedEnv), pid) {
		return AdmitRecord{Outcome: "inside"} // its parent already has a place
	}
	if need < smallPeak {
		return AdmitRecord{PredictedMB: need / mib, Outcome: "small"} // no place in the line would help anybody
	}
	cfg := loadAdmitConfig()
	cfg.maxWait, cfg.hard = maxWait, true
	g := &gate{cfg: cfg, view: view, pid: pid, kind: tool, now: time.Now, sleep: time.Sleep, say: sayStderr}
	rec, _ := watch(cfg.lockWait+10*time.Second+cfg.poll, func(beat func()) (AdmitRecord, bool) {
		g.beat = beat
		r := AdmitRecord{PredictedMB: need / mib}
		var err error
		switch held, e := g.holds(); {
		case e != nil:
			err = e
		case held:
			r.Outcome = "held"
		case view.cardHeld(pid):
			r.Outcome = "gpu"
			err = g.reserve(need, verb)
		default:
			r, err = g.wait(need, verb)
		}
		if err != nil {
			r.Outcome, r.Fault = "fault", err.Error()
		}
		return r, true
	})
	return *rec
}

// holds reports whether the pid already has a place.
func (g *gate) holds() (held bool, err error) {
	if g.view.start(g.pid) == 0 {
		return false, errors.New("no such process")
	}
	err = withState(g.cfg, g.view, func(s *admitState) {
		for _, t := range s.Running {
			held = held || t.Pid == g.pid
		}
	})
	return held, err
}

func logHold(line []byte) {
	path := filepath.Join(filepath.Dir(spoolDir()), "admit", "holds.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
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
