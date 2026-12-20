package buildtrace

import "testing"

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
