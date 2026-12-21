package buildtrace

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Summary is what `buildtrace query` prints and what the publisher sends as
// bus.build.summary.v1. Totals count top-level runs only: a traced `make gate`
// already includes the CPU of the cargo test it ran.
type Summary struct {
	Since        string       `json:"since"`
	Until        string       `json:"until"`
	Host         string       `json:"host"`
	Runs         int          `json:"runs"`
	TopLevel     int          `json:"top_level_runs"`
	WallS        float64      `json:"wall_s"`
	CPUS         float64      `json:"cpu_s"`
	Fails        int          `json:"fails"`
	ByRepo       []RepoRow    `json:"by_repo"`
	SlowestVerbs []VerbRow    `json:"slowest_verbs"`
	Tools        []Row        `json:"tools"`
	Who          []Row        `json:"who"`
	Cache        CacheSummary `json:"cache"`
	OverheadUs   Quantiles    `json:"pre_exec_us"`

	Admission AdmissionSummary `json:"admission"`
}

// AdmissionSummary totals what the memory gate cost, nested runs included.
type AdmissionSummary struct {
	Gated    int     `json:"gated_runs"`
	Waited   int     `json:"waited_runs"`
	WaitS    float64 `json:"wait_s"`
	MaxWaitS float64 `json:"max_wait_s"`
	Timeouts int     `json:"timeouts"`
	Faults   int     `json:"faults"`
}

func (a *AdmissionSummary) add(r *AdmitRecord) {
	if r == nil {
		return
	}
	a.Gated++
	if r.WaitS >= 1 || r.Outcome == "waited" || r.Outcome == "timeout" {
		a.Waited++
	}
	a.WaitS = round3(a.WaitS + r.WaitS)
	a.MaxWaitS = max(a.MaxWaitS, r.WaitS)
	switch r.Outcome {
	case "timeout":
		a.Timeouts++
	case "fault":
		a.Faults++
	}
}

type Row struct {
	Key   string  `json:"key"`
	Runs  int     `json:"runs"`
	WallS float64 `json:"wall_s"`
	CPUS  float64 `json:"cpu_s"`
	Fails int     `json:"fails"`
}

type RepoRow struct {
	Row
	Worktrees []Row `json:"worktrees"`
}

type VerbRow struct {
	Tool    string  `json:"tool"`
	Verb    string  `json:"verb"`
	Repo    string  `json:"repo"`
	Runs    int     `json:"runs"`
	WallS   float64 `json:"wall_s"`
	WallP50 float64 `json:"wall_p50"`
	WallP95 float64 `json:"wall_p95"`
	WallMax float64 `json:"wall_max"`
	CPUS    float64 `json:"cpu_s"`
	MaxRSS  int64   `json:"max_rss_kb"`
}

type CacheSummary struct {
	CargoPool map[string]int `json:"cargo_pool"`
	PoolRate  *float64       `json:"cargo_pool_hit_rate"`
	Reasons   map[string]int `json:"cargo_pool_miss_reasons"`
	Sccache   SccacheDelta   `json:"sccache"`
	SccRate   *float64       `json:"sccache_hit_rate"`
	SccRuns   int            `json:"sccache_runs"`
}

type Quantiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	Max float64 `json:"max"`
}

func quant(xs []float64) Quantiles {
	if len(xs) == 0 {
		return Quantiles{}
	}
	sort.Float64s(xs)
	at := func(q float64) float64 { return xs[int(q*float64(len(xs)-1)+0.5)] }
	return Quantiles{P50: round3(at(0.5)), P95: round3(at(0.95)), Max: round3(xs[len(xs)-1])}
}

// A test that builds a throwaway repo would fill the per-repo table with one row per temp dir.
func scratchPath(p string) bool {
	return strings.HasPrefix(p, "/tmp/") || strings.Contains(p, "/pytest-of-") || strings.Contains(p, "/data2/tmp/")
}

func repoOf(r Record) string {
	if scratchPath(worktreeOf(r)) {
		return "(test scratch)"
	}
	if r.Git != nil && r.Git.Repo != "" {
		return r.Git.Repo
	}
	return "(no repo)"
}

func worktreeOf(r Record) string {
	if r.Git == nil {
		return r.Cwd
	}
	return r.Git.Toplevel
}

type acc struct{ Row }

func (a *acc) add(r Record) {
	a.Runs++
	a.WallS += r.WallS
	a.CPUS += r.UserS + r.SysS
	if r.Exit != 0 {
		a.Fails++
	}
}

func rows(m map[string]*acc, limit int) []Row {
	out := make([]Row, 0, len(m))
	for k, a := range m {
		row := a.Row
		row.Key, row.WallS, row.CPUS = k, round3(row.WallS), round3(row.CPUS)
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CPUS != out[j].CPUS {
			return out[i].CPUS > out[j].CPUS
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// summarize aggregates records; limit bounds every list.
func summarize(recs []Record, since, until time.Time, limit int) Summary {
	s := Summary{Since: since.UTC().Format(time.RFC3339), Until: until.UTC().Format(time.RFC3339), Runs: len(recs)}
	s.Host, _ = os.Hostname()
	repos, trees := map[string]*acc{}, map[string]map[string]*acc{}
	tools, who := map[string]*acc{}, map[string]*acc{}
	type vk struct{ tool, verb, repo string }
	verbs := map[vk][]Record{}
	pool := map[string]int{}
	reasons := map[string]int{}
	var pre []float64
	ids := map[string]bool{}
	for _, r := range recs {
		ids[r.ID] = true
	}
	for _, r := range recs {
		verbs[vk{r.Tool, r.Verb, repoOf(r)}] = append(verbs[vk{r.Tool, r.Verb, repoOf(r)}], r)
		pre = append(pre, float64(r.PreUs))
		s.Admission.add(r.Admit)
		if r.Cache != nil && r.Cache.CargoPool != nil {
			pool[r.Cache.CargoPool.Event]++
			if r.Cache.CargoPool.Event == "miss" {
				reasons[r.Cache.CargoPool.Reason]++
			}
		}
		if r.Cache != nil && r.Cache.Sccache != nil {
			d := r.Cache.Sccache
			s.Cache.SccRuns++
			s.Cache.Sccache.Requests += d.Requests
			s.Cache.Sccache.Hits += d.Hits
			s.Cache.Sccache.Misses += d.Misses
			s.Cache.Sccache.NotCacheable += d.NotCacheable
		}
		if r.Parent != "" && ids[r.Parent] {
			continue // counted inside its parent
		}
		s.TopLevel++
		s.WallS += r.WallS
		s.CPUS += r.UserS + r.SysS
		if r.Exit != 0 {
			s.Fails++
		}
		repo := repoOf(r)
		for _, m := range []struct {
			m map[string]*acc
			k string
		}{{repos, repo}, {tools, r.Tool}, {who, r.Who.Label}} {
			if m.m[m.k] == nil {
				m.m[m.k] = &acc{}
			}
			m.m[m.k].add(r)
		}
		if trees[repo] == nil {
			trees[repo] = map[string]*acc{}
		}
		wt := worktreeOf(r)
		if trees[repo][wt] == nil {
			trees[repo][wt] = &acc{}
		}
		trees[repo][wt].add(r)
	}
	s.WallS, s.CPUS = round3(s.WallS), round3(s.CPUS)
	for _, row := range rows(repos, limit) {
		s.ByRepo = append(s.ByRepo, RepoRow{Row: row, Worktrees: rows(trees[row.Key], 3)})
	}
	s.Tools, s.Who = rows(tools, limit), rows(who, limit)
	for k, rs := range verbs {
		v := VerbRow{Tool: k.tool, Verb: k.verb, Repo: k.repo, Runs: len(rs)}
		walls := make([]float64, 0, len(rs))
		for _, r := range rs {
			v.WallS += r.WallS
			v.CPUS += r.UserS + r.SysS
			v.MaxRSS = max(v.MaxRSS, r.MaxRSSKB)
			walls = append(walls, r.WallS)
		}
		q := quant(walls)
		v.WallP50, v.WallP95, v.WallMax = q.P50, q.P95, q.Max
		v.WallS, v.CPUS = round3(v.WallS), round3(v.CPUS)
		s.SlowestVerbs = append(s.SlowestVerbs, v)
	}
	sort.Slice(s.SlowestVerbs, func(i, j int) bool {
		a, b := s.SlowestVerbs[i], s.SlowestVerbs[j]
		if a.WallS != b.WallS {
			return a.WallS > b.WallS
		}
		return a.Tool+a.Verb+a.Repo < b.Tool+b.Verb+b.Repo
	})
	if limit > 0 && len(s.SlowestVerbs) > limit {
		s.SlowestVerbs = s.SlowestVerbs[:limit]
	}
	s.Cache.CargoPool, s.Cache.Reasons = pool, reasons
	if n := pool["hit"] + pool["miss"]; n > 0 {
		r := round3(float64(pool["hit"]) / float64(n))
		s.Cache.PoolRate = &r
	}
	if n := s.Cache.Sccache.Hits + s.Cache.Sccache.Misses; n > 0 {
		r := round3(float64(s.Cache.Sccache.Hits) / float64(n))
		s.Cache.SccRate = &r
	}
	s.OverheadUs = quant(pre)
	return s
}

// parseSince takes 90m, 24h, 7d, or an RFC3339 time.
func parseSince(s string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if n, ok := strings.CutSuffix(s, "d"); ok {
		d, err := strconv.Atoi(n)
		if err != nil {
			return time.Time{}, err
		}
		return now.Add(-time.Duration(d) * 24 * time.Hour), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Time{}, err
	}
	return now.Add(-d), nil
}

func cmdQuery(args []string) int {
	sinceS, dir, limit, repo, raw := "24h", spoolDir(), 10, "", false
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch args[i] {
		case "--since":
			sinceS = next()
		case "--spool":
			dir = next()
		case "--limit":
			limit, _ = strconv.Atoi(next())
		case "--repo":
			repo = next()
		case "--runs":
			raw = true
		default:
			fmt.Fprintf(os.Stderr, "buildtrace query: unknown flag %q\n", args[i])
			return 2
		}
	}
	now := time.Now()
	since, err := parseSince(sinceS, now)
	if err != nil {
		fmt.Fprintf(os.Stderr, "buildtrace query: bad --since %q\n", sinceS)
		return 2
	}
	recs := readSince(dir, since)
	if repo != "" {
		kept := recs[:0]
		for _, r := range recs {
			if repoOf(r) == repo {
				kept = append(kept, r)
			}
		}
		recs = kept
	}
	joinCargoPool(recs, loadPoolEvents(cargoPoolLog()))
	enc := json.NewEncoder(os.Stdout)
	if raw {
		for _, r := range recs {
			_ = enc.Encode(r)
		}
		return 0
	}
	enc.SetIndent("", "  ")
	_ = enc.Encode(summarize(recs, since, now, limit))
	return 0
}
