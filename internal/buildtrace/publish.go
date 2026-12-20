package buildtrace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const (
	RunChannel     = "bus.build.run.v1"
	SummaryChannel = "bus.build.summary.v1"
	batchSize      = 200
	retainDays     = 90
	summaryEvery   = 15 * time.Minute
)

type fileCursor struct {
	Ino uint64 `json:"ino"`
	Off int64  `json:"off"`
}

type cursorState struct {
	Files       map[string]fileCursor `json:"files"`
	LastSummary string                `json:"last_summary,omitempty"`
}

func cursorPath(dir string) string { return filepath.Join(filepath.Dir(dir), "publish-cursor.json") }

func loadCursor(path string) cursorState {
	var c cursorState
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Files == nil {
		c.Files = map[string]fileCursor{}
	}
	return c
}

func saveCursor(path string, c cursorState) error {
	b, _ := json.Marshal(c)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Publisher reads the spool from its cursor and publishes in batches.
type Publisher struct {
	Spool   string
	Nervous string
	DryRun  bool
	Now     func() time.Time
	// Publish sends one batch of JSONL payloads to a channel; nil uses nervous publish-batch.
	Publish func(channel string, lines [][]byte) error
}

type PublishResult struct {
	Published int    `json:"published"`
	Batches   int    `json:"batches"`
	Summary   bool   `json:"summary"`
	Removed   int    `json:"removed_files"`
	Error     string `json:"error,omitempty"`
}

// Run publishes every unpublished complete line. The cursor advances per batch,
// so a failed batch is retried next run and nothing goes out twice.
func (p *Publisher) Run() PublishResult {
	var res PublishResult
	now := p.Now()
	cpath := cursorPath(p.Spool)
	cur := loadCursor(cpath)
	for _, path := range spoolFiles(p.Spool) {
		base := filepath.Base(path)
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		ino := st.Sys().(*syscall.Stat_t).Ino
		c := cur.Files[base]
		if c.Ino != ino || c.Off > st.Size() {
			c = fileCursor{Ino: ino}
		}
		if c.Off == st.Size() {
			cur.Files[base] = c
			continue
		}
		recs, ends, end, err := readLines(path, c.Off)
		if err != nil {
			continue
		}
		enrich(recs)
		for i := 0; i < len(recs); i += batchSize {
			j := min(i+batchSize, len(recs))
			lines := make([][]byte, 0, j-i)
			for _, r := range recs[i:j] {
				b, _ := json.Marshal(r)
				lines = append(lines, b)
			}
			if err := p.send(RunChannel, lines); err != nil {
				res.Error = err.Error()
				_ = saveCursor(cpath, cur)
				return res
			}
			res.Published += j - i
			res.Batches++
			if j == len(recs) {
				c.Off = end
			} else {
				c.Off = ends[j-1]
			}
			cur.Files[base] = c
			if !p.DryRun {
				_ = saveCursor(cpath, cur)
			}
		}
		if len(recs) == 0 {
			c.Off = end
			cur.Files[base] = c
		}
	}
	last, _ := time.Parse(time.RFC3339, cur.LastSummary)
	if res.Published > 0 || now.Sub(last) >= summaryEvery {
		since := now.Add(-24 * time.Hour)
		recs := readSince(p.Spool, since)
		joinCargoPool(recs, loadPoolEvents(cargoPoolLog()))
		sum := summarize(recs, since, now, 10)
		b, _ := json.Marshal(sum)
		if err := p.send(SummaryChannel, [][]byte{b}); err == nil {
			res.Summary = true
			cur.LastSummary = now.UTC().Format(time.RFC3339)
		} else {
			res.Error = err.Error()
		}
	}
	res.Removed = p.prune(&cur, now)
	if !p.DryRun {
		_ = saveCursor(cpath, cur)
	}
	return res
}

func (p *Publisher) prune(cur *cursorState, now time.Time) int {
	n := 0
	for _, path := range spoolFiles(p.Spool) {
		d, ok := fileDate(path)
		if !ok || now.Sub(d) < retainDays*24*time.Hour {
			continue
		}
		base := filepath.Base(path)
		st, err := os.Stat(path)
		if err != nil || cur.Files[base].Off < st.Size() {
			continue // never drop unpublished lines
		}
		if p.DryRun || os.Remove(path) == nil {
			delete(cur.Files, base)
			n++
		}
	}
	return n
}

func (p *Publisher) send(channel string, lines [][]byte) error {
	if p.DryRun {
		for _, l := range lines {
			fmt.Printf("%s %s\n", channel, l)
		}
		return nil
	}
	if p.Publish != nil {
		return p.Publish(channel, lines)
	}
	return nervousBatch(p.Nervous, channel, lines)
}

// nervousBatch pipes JSONL into `nervous publish-batch`. A batch counts as sent
// when every line was published or rejected (rejects are dead-lettered there).
func nervousBatch(bin, channel string, lines [][]byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(30+len(lines)/10)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "publish-batch", channel)
	cmd.Env = append(os.Environ(), "NERVOUS_SOURCE=/buildtrace")
	cmd.Stdin = bytes.NewReader(append(bytes.Join(lines, []byte("\n")), '\n'))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		return err
	}
	var sum struct {
		Published int               `json:"published"`
		Rejected  []json.RawMessage `json:"rejected"`
	}
	lastLine := bytes.TrimSpace(out)
	if i := bytes.LastIndexByte(lastLine, '\n'); i >= 0 {
		lastLine = lastLine[i+1:]
	}
	if json.Unmarshal(lastLine, &sum) != nil || (code != 0 && code != 2) || sum.Published+len(sum.Rejected) != len(lines) {
		return fmt.Errorf("publish-batch %s exit %d: %s", channel, code, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}

func findNervous(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if e := os.Getenv("NERVOUS_BIN"); e != "" {
		return e
	}
	p := filepath.Join(os.Getenv("HOME"), "projects", "nervous-bus", "sdk", "shell", "nervous")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return "nervous"
}

func cmdPublish(args []string) int {
	p := &Publisher{Spool: spoolDir(), Now: time.Now}
	nervous := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--spool":
			if i+1 < len(args) {
				i++
				p.Spool = args[i]
			}
		case "--nervous":
			if i+1 < len(args) {
				i++
				nervous = args[i]
			}
		case "--dry-run":
			p.DryRun = true
		default:
			fmt.Fprintf(os.Stderr, "buildtrace publish: unknown flag %q\n", args[i])
			return 2
		}
	}
	p.Nervous = findNervous(nervous)
	res := p.Run()
	b, _ := json.Marshal(res)
	fmt.Fprintln(os.Stderr, string(b))
	if res.Error != "" {
		return 1
	}
	return 0
}
