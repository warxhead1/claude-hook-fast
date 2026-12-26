package buildtrace

// The memory cap on a headless Blender. The admission gate predicts a job's peak
// from its history, so a script that suddenly needs ten times more gets in, and
// the whole box then swaps for minutes. The cap stops that one job with a message
// its author can act on. Interactive Blender has none.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Of 5,804 headless runs up to 2026-12-25 one needed more than 10.4 GB. It took
// 27 GB and stalled every process on the box for five minutes.
const defaultCap = 12 * 1024 * mib

// capLimit reads BUILDTRACE_BLENDER_CAP_MB, else the file `blender-cap-mb` in the
// admission state directory. 0 means no cap.
func capLimit() int64 {
	if n := envMB("BUILDTRACE_BLENDER_CAP_MB", -1); n >= 0 {
		return n
	}
	if b, err := readSmall(filepath.Join(filepath.Dir(spoolDir()), "admit", "blender-cap-mb")); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n >= 0 {
			return n * mib
		}
	}
	return defaultCap
}

// treeMemory is the memory that only this process tree holds, swapped pages
// included: a runaway on a full box grows in swap while its resident size stands
// still. It also returns the tree's processes with their start times.
func treeMemory(root int) (total int64, procs map[int]uint64) {
	procs = map[int]uint64{}
	walkTree(root, func(pid int, stat []string) {
		procs[pid], _ = strconv.ParseUint(stat[19], 10, 64)
		b, _ := readSmall("/proc/" + strconv.Itoa(pid) + "/status")
		for _, line := range strings.Split(string(b), "\n") {
			key, rest, _ := strings.Cut(line, ":")
			if key == "RssAnon" || key == "RssShmem" || key == "VmSwap" {
				if f := strings.Fields(rest); len(f) > 0 {
					kb, _ := strconv.ParseInt(f[0], 10, 64)
					total += kb * 1024
				}
			}
		}
	})
	return total, procs
}

// capWatch stops the tree below pid when it holds more than limit. The func it
// returns ends the watch and reports the size at which it stopped the job, or 0.
func capWatch(pid int, limit int64, say func(string)) (stop func() int64) {
	if limit <= 0 {
		return func() int64 { return 0 }
	}
	ended, result := make(chan struct{}), make(chan int64, 1)
	go func() {
		var hit int64
		defer func() {
			_ = recover()
			result <- hit
		}()
		for {
			used, procs := treeMemory(pid)
			if used > limit {
				hit = used
				say(fmt.Sprintf("buildtrace: stopped Blender at %.1f GB, over the %.0f GB limit for one job, before it could push every lane into swap. "+
					"Make the script use less memory (a lower subdivision level, fewer copies kept, arrays worked in chunks). "+
					"If it needs this much, run it with BUILDTRACE_BLENDER_CAP_MB=%d\n", gb(used), gb(limit), 2*used/mib))
				endTree(procs, 5*time.Second)
				return
			}
			// A fast allocator fills a few GB per second, so the last half is watched closely.
			nap := time.Second
			if used > limit/2 {
				nap = 200 * time.Millisecond
			}
			select {
			case <-ended:
				return
			case <-time.After(nap):
			}
		}
	}()
	return func() int64 {
		close(ended)
		return <-result
	}
}

// endTree sends SIGTERM to each process and SIGKILL to those left after grace.
// The start time guards against a reused pid.
func endTree(procs map[int]uint64, grace time.Duration) {
	send := func(sig syscall.Signal) (alive int) {
		for pid, start := range procs {
			if start != 0 && (linuxProcs{}).start(pid) == start {
				alive++
				_ = syscall.Kill(pid, sig)
			}
		}
		return alive
	}
	send(syscall.SIGTERM)
	for end := time.Now().Add(grace); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if send(0) == 0 {
			return
		}
	}
	send(syscall.SIGKILL)
}

// walkTree calls fn for root and each process below it, found through each
// thread's children list.
func walkTree(root int, fn func(pid int, stat []string)) {
	seen := map[int]bool{}
	for todo := []int{root}; len(todo) > 0; {
		p := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		f := statFields(p)
		if seen[p] || f == nil {
			continue
		}
		seen[p] = true
		fn(p, f)
		task := "/proc/" + strconv.Itoa(p) + "/task/"
		d, err := os.Open(task)
		if err != nil {
			continue // it exited
		}
		tids, _ := d.Readdirnames(-1)
		d.Close()
		for _, tid := range tids {
			b, _ := readSmall(task + tid + "/children")
			for _, c := range strings.Fields(string(b)) {
				if pid, err := strconv.Atoi(c); err == nil {
					todo = append(todo, pid)
				}
			}
		}
	}
}
