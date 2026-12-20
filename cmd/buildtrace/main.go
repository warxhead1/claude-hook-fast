// buildtrace records every build and test run on the host; see internal/buildtrace.
package main

import (
	"os"

	"github.com/warxhead1/claude-hook-fast/internal/buildtrace"
)

func main() { os.Exit(buildtrace.Main(os.Args)) }
