package buildtrace

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SccacheDelta is the change in the shared sccache server's counters across one
// run. Concurrent builds share the server, so Overlap marks a delta that may
// include another run's compiles (set by the publisher).
type SccacheDelta struct {
	Requests     int64 `json:"requests"`
	Hits         int64 `json:"hits"`
	Misses       int64 `json:"misses"`
	NotCacheable int64 `json:"not_cacheable"`
	Overlap      bool  `json:"overlap,omitempty"`
}

type counts struct {
	Counts map[string]int64 `json:"counts"`
}

type sccacheStats struct {
	Stats struct {
		CompileRequests      int64  `json:"compile_requests"`
		RequestsNotCacheable int64  `json:"requests_not_cacheable"`
		CacheHits            counts `json:"cache_hits"`
		CacheMisses          counts `json:"cache_misses"`
	} `json:"stats"`
}

func sum(m map[string]int64) (n int64) {
	for _, v := range m {
		n += v
	}
	return
}

func (s *sccacheStats) delta(before *sccacheStats) *SccacheDelta {
	d := &SccacheDelta{
		Requests:     s.Stats.CompileRequests - before.Stats.CompileRequests,
		Hits:         sum(s.Stats.CacheHits.Counts) - sum(before.Stats.CacheHits.Counts),
		Misses:       sum(s.Stats.CacheMisses.Counts) - sum(before.Stats.CacheMisses.Counts),
		NotCacheable: s.Stats.RequestsNotCacheable - before.Stats.RequestsNotCacheable,
	}
	if d.Requests < 0 { // the server restarted mid-run
		return nil
	}
	return d
}

// usesSccache: RUSTC_WRAPPER names sccache, or ~/.cargo/config.toml does.
func usesSccache() bool {
	if w, ok := os.LookupEnv("RUSTC_WRAPPER"); ok {
		return strings.Contains(w, "sccache")
	}
	b, _ := readSmall(filepath.Join(os.Getenv("HOME"), ".cargo", "config.toml"))
	return strings.Contains(string(b), "sccache")
}

// readSccache asks a running server for its counters. It never starts one: a
// server started from here would live in the build's cgroup.
func readSccache() *sccacheStats {
	port := os.Getenv("SCCACHE_SERVER_PORT")
	if port == "" {
		port = "4226"
	}
	if !listening(port) {
		return nil
	}
	bin := "sccache"
	if w := os.Getenv("RUSTC_WRAPPER"); strings.Contains(w, "sccache") && filepath.IsAbs(w) {
		bin = w
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--show-stats", "--stats-format=json").Output()
	if err != nil {
		return nil
	}
	var s sccacheStats
	if json.Unmarshal(out, &s) != nil {
		return nil
	}
	return &s
}

// listening reports whether something accepts on 127.0.0.1:port. A raw connect
// keeps the net package (and its init cost) out of the hot binary.
func listening(port string) bool {
	n, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer syscall.Close(fd)
	return syscall.Connect(fd, &syscall.SockaddrInet4{Port: n, Addr: [4]byte{127, 0, 0, 1}}) == nil
}
