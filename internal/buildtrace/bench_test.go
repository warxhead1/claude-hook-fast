package buildtrace

import (
	"strings"
	"testing"
)

// BenchmarkTraceRunTrue is the traced path's own cost per call, without process
// start-up: run it with -cpuprofile to see where the time goes.
func BenchmarkTraceRunTrue(b *testing.B) {
	b.Setenv("BUILDTRACE_SPOOL", b.TempDir())
	for i := 0; i < b.N; i++ {
		if code := traceRun("/usr/bin/true", nil, "true", "", ""); code != 0 {
			b.Fatal(code)
		}
	}
}

// BenchmarkPredictPeak is what the memory gate adds to a small Blender job: one
// read back through the spool. The unknown case reads all of it.
func BenchmarkPredictPeak(b *testing.B) {
	dir := b.TempDir()
	day := make([]Record, 0, 4000)
	day = append(day, run("python:old.py", "game", 2, 0))
	for range cap(day) - 1 {
		day = append(day, run("python:other.py", strings.Repeat("x", 900), 1, 0))
	}
	spoolWith(b, dir, "2026-01-01", day...)
	for _, verb := range []string{"python:other.py", "python:none.py"} {
		b.Run(verb, func(b *testing.B) {
			for b.Loop() {
				predictPeak(dir, verb, strings.Repeat("x", 900))
			}
		})
	}
}
