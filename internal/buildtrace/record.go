package buildtrace

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Record is one spool line. The publisher sends it as the data of a
// bus.build.run.v1 event, plus the fields it adds (tree, cache.cargo_pool).
type Record struct {
	V        int      `json:"v"`
	ID       string   `json:"id"`
	Parent   string   `json:"parent,omitempty"`
	Host     string   `json:"host"`
	Tool     string   `json:"tool"`
	Verb     string   `json:"verb"`
	Argv     []string `json:"argv"`
	Start    string   `json:"start"`
	WallS    float64  `json:"wall_s"`
	UserS    float64  `json:"user_s"`
	SysS     float64  `json:"sys_s"`
	MaxRSSKB int64    `json:"max_rss_kb"`
	Exit     int      `json:"exit"`
	Signal   string   `json:"signal,omitempty"`
	Pid      int      `json:"pid"`
	PreUs    int64    `json:"pre_us"`
	Cwd      string   `json:"cwd"`
	Git      *GitID   `json:"git,omitempty"`
	Who      Who      `json:"who"`
	Cache    *Cache   `json:"cache,omitempty"`
	Partial  bool     `json:"partial,omitempty"`

	Admit    *AdmitRecord `json:"admit,omitempty"`      // headless Blender only
	CapHitMB int64        `json:"cap_hit_mb,omitempty"` // the size at which the cap stopped it
}

// Cache holds the cache facts that are cheap to get.
type Cache struct {
	Sccache   *SccacheDelta   `json:"sccache,omitempty"`
	CargoPool *CargoPoolEvent `json:"cargo_pool,omitempty"`
}

const maxLine = 8000

// spoolDir is where the hot path appends. BUILDTRACE_SPOOL overrides it.
func spoolDir() string {
	if d := os.Getenv("BUILDTRACE_SPOOL"); d != "" {
		return d
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/eric"
	}
	return filepath.Join(home, "data2", "buildtrace", "spool")
}

func spoolFile(dir string, t time.Time) string {
	return filepath.Join(dir, "runs-"+t.UTC().Format("2006-01-02")+".jsonl")
}

// spoolFD is an append-only descriptor; raw syscalls keep the os package's
// poller registration and fcntl probes off the hot path.
type spoolFD int

func (f spoolFD) Write(b []byte) (int, error) { return syscall.Write(int(f), b) }
func (f spoolFD) Close() error                { return syscall.Close(int(f)) }

// openSpool opens today's spool file for appending; -1 when it cannot.
func openSpool(t time.Time) spoolFD {
	dir := spoolDir()
	path := spoolFile(dir, t)
	flags := syscall.O_WRONLY | syscall.O_APPEND | syscall.O_CREAT | syscall.O_CLOEXEC
	fd, err := syscall.Open(path, flags, 0o644)
	if err == syscall.ENOENT {
		if os.MkdirAll(dir, 0o755) == nil {
			fd, err = syscall.Open(path, flags, 0o644)
		}
	}
	if err != nil {
		return -1
	}
	return spoolFD(fd)
}

// readSmall reads a small file with raw syscalls (proc files, .git metadata).
func readSmall(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	buf := make([]byte, 0, 4096)
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := syscall.Read(fd, buf[len(buf):cap(buf)])
		if n > 0 {
			buf = buf[:len(buf)+n]
		}
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return buf, nil
		}
	}
}

// writeRecord appends one line in a single write, so concurrent writers never
// interleave (O_APPEND moves to the end and writes under the inode lock).
func writeRecord(f spoolFD, rec *Record) {
	if rec.Host == "" {
		rec.Host, _ = os.Hostname()
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if len(b) > maxLine {
		rec.Argv = rec.Argv[:min(len(rec.Argv), 4)]
		rec.Who.Chain = nil
		if b, err = json.Marshal(rec); err != nil || len(b) > maxLine {
			return
		}
	}
	_, _ = f.Write(append(b, '\n'))
}

// newID is sortable by time: 12 hex digits of milliseconds, then 8 random bytes.
func newID(t time.Time) string {
	var r [8]byte
	u := rand.Uint64() // runtime-seeded; crypto/rand would pull math/big into init
	for i := range r {
		r[i] = byte(u >> (8 * i))
	}
	ms := uint64(t.UnixMilli())
	var b [6]byte
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	return hex.EncodeToString(b[:]) + hex.EncodeToString(r[:])
}

const (
	maxArgs   = 24
	maxArgLen = 200
)

var secretWords = []string{"token", "secret", "passwd", "password", "apikey", "api_key", "api-key", "auth", "credential", "bearer"}

// looksSecret matches a flag or key name that carries a credential. A plain
// substring scan: a regexp would cost its compile on every process start.
func looksSecret(s string) bool {
	s = strings.ToLower(s)
	for _, w := range secretWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// redactArgs bounds argv and hides values that look like credentials: the value
// of `--token=x` and the argument after `--token`.
func redactArgs(args []string) []string {
	out := make([]string, 0, min(len(args), maxArgs+1))
	hideNext := false
	for i, a := range args {
		if i >= maxArgs {
			out = append(out, "...")
			break
		}
		switch {
		case hideNext:
			a, hideNext = "***", false
		case strings.HasPrefix(a, "-") && looksSecret(a):
			if k, _, ok := strings.Cut(a, "="); ok {
				a = k + "=***"
			} else {
				hideNext = true
			}
		case strings.Contains(a, "=") && looksSecret(strings.SplitN(a, "=", 2)[0]):
			a = strings.SplitN(a, "=", 2)[0] + "=***"
		}
		if len(a) > maxArgLen {
			a = a[:maxArgLen] + "..."
		}
		out = append(out, a)
	}
	return out
}

func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

var sigNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT",
	syscall.SIGILL: "SIGILL", syscall.SIGTRAP: "SIGTRAP", syscall.SIGABRT: "SIGABRT",
	syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE", syscall.SIGKILL: "SIGKILL",
	syscall.SIGUSR1: "SIGUSR1", syscall.SIGSEGV: "SIGSEGV", syscall.SIGUSR2: "SIGUSR2",
	syscall.SIGPIPE: "SIGPIPE", syscall.SIGALRM: "SIGALRM", syscall.SIGTERM: "SIGTERM",
	syscall.SIGXCPU: "SIGXCPU", syscall.SIGXFSZ: "SIGXFSZ",
}

func signalName(s syscall.Signal) string {
	if n, ok := sigNames[s]; ok {
		return n
	}
	return "SIG" + s.String()
}
