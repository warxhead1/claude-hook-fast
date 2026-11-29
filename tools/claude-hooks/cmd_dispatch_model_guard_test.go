package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type dispatchStep struct {
	name      string
	offset    time.Duration
	tool      string
	sessionID string
	model     string
	isolation string
	wantLane  int // 0 means expect empty stdout; >0 means expect warning for lane N
}

func runDispatchModelGuardWithStdin(t *testing.T, stdinJSON string) string {
	t.Helper()

	rIn, wIn, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if _, err := io.WriteString(wIn, stdinJSON); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = wIn.Close()

	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}

	oldStdin, oldStdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = rIn, wOut
	defer func() {
		os.Stdin, os.Stdout = oldStdin, oldStdout
		_ = rIn.Close()
		_ = rOut.Close()
	}()

	cmdDispatchModelGuard()
	_ = wOut.Close()

	out, err := io.ReadAll(rOut)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	return string(out)
}

func makeDispatchInputJSON(t *testing.T, tool, sessionID, model, isolation string) string {
	t.Helper()
	ti := map[string]any{
		"description": "implement feature",
		"prompt":      "do the work",
		"model":       model,
	}
	if isolation != "" {
		ti["isolation"] = isolation
	}
	payload := map[string]any{
		"tool_name":  tool,
		"session_id": sessionID,
		"tool_input": ti,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal hook input: %v", err)
	}
	return string(b)
}

func assertNeonFanoutWarning(t *testing.T, stdout string, wantLane int) {
	t.Helper()
	trimmed := strings.TrimSpace(stdout)
	if wantLane == 0 {
		if trimmed != "" {
			t.Fatalf("expected empty stdout, got: %s", trimmed)
		}
		return
	}
	if trimmed == "" {
		t.Fatalf("expected PreToolUse warning for lane %d, got empty stdout", wantLane)
	}

	var got map[string]map[string]any
	if err := json.Unmarshal([]byte(trimmed), &got); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\nraw: %s", err, trimmed)
	}
	hso, ok := got["hookSpecificOutput"]
	if !ok {
		t.Fatalf("missing hookSpecificOutput in %s", trimmed)
	}
	if hso["hookEventName"] != "PreToolUse" {
		t.Fatalf("hookEventName = %v, want PreToolUse", hso["hookEventName"])
	}
	for _, forbidden := range []string{"permissionDecision", "updatedInput"} {
		if _, exists := hso[forbidden]; exists {
			t.Fatalf("warning must not set %s (must never block or mutate)", forbidden)
		}
	}
	ctx, _ := hso["additionalContext"].(string)
	wantSubstrings := []string{
		neonFanoutContext(wantLane),
		"Implementation lanes default to Neon via neon-run (orchestrator-profile.md, Prefer Neon lanes).",
		"Keep Claude for judgment lanes and one review per wave.",
		"State the per-tier plan in one line before fanning out.",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(ctx, want) {
			t.Fatalf("additionalContext missing %q\ngot: %s", want, ctx)
		}
	}
}

func TestDispatchModelGuard_NeonFanoutWarning(t *testing.T) {
	baseTime := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		corruptInit bool
		steps       []dispatchStep
	}{
		{
			name: "dispatches 1 and 2 silent, dispatch 3 and 4 warn across models and Agent/Task",
			steps: []dispatchStep{
				{name: "1st opus Agent", tool: "Agent", sessionID: "sess-1", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "2nd sonnet Task", tool: "Task", sessionID: "sess-1", model: "sonnet", isolation: "worktree", wantLane: 0},
				{name: "3rd fable Agent", tool: "Agent", sessionID: "sess-1", model: "fable", isolation: "worktree", wantLane: 3},
				{name: "4th claude-opus id", tool: "Agent", sessionID: "sess-1", model: "claude-opus-4-6", isolation: "worktree", wantLane: 4},
			},
		},
		{
			name: "haiku model and missing isolation never count",
			steps: []dispatchStep{
				{name: "1st opus worktree", tool: "Agent", sessionID: "sess-filter", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "2nd sonnet worktree", tool: "Agent", sessionID: "sess-filter", model: "sonnet", isolation: "worktree", wantLane: 0},
				{name: "haiku worktree ignored", tool: "Agent", sessionID: "sess-filter", model: "haiku", isolation: "worktree", wantLane: 0},
				{name: "claude-haiku worktree ignored", tool: "Agent", sessionID: "sess-filter", model: "claude-haiku-4-5", isolation: "worktree", wantLane: 0},
				{name: "opus without isolation ignored", tool: "Agent", sessionID: "sess-filter", model: "opus", isolation: "", wantLane: 0},
				{name: "sonnet non-worktree isolation ignored", tool: "Task", sessionID: "sess-filter", model: "sonnet", isolation: "none", wantLane: 0},
				{name: "3rd real implementer warns at lane 3", tool: "Agent", sessionID: "sess-filter", model: "claude-sonnet-4-6", isolation: "worktree", wantLane: 3},
			},
		},
		{
			name: "another session_id has its own count",
			steps: []dispatchStep{
				{name: "sess-A #1", tool: "Agent", sessionID: "sess-A", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "sess-A #2", tool: "Agent", sessionID: "sess-A", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "sess-B #1", tool: "Agent", sessionID: "sess-B", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "sess-B #2", tool: "Agent", sessionID: "sess-B", model: "sonnet", isolation: "worktree", wantLane: 0},
				{name: "sess-A #3 warns", tool: "Agent", sessionID: "sess-A", model: "opus", isolation: "worktree", wantLane: 3},
				{name: "sess-B #3 warns independently", tool: "Task", sessionID: "sess-B", model: "fable", isolation: "worktree", wantLane: 3},
			},
		},
		{
			name: "entries older than 2h drop out",
			steps: []dispatchStep{
				{name: "t=0 #1", offset: 0, tool: "Agent", sessionID: "sess-win", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "t=10m #2", offset: 10 * time.Minute, tool: "Agent", sessionID: "sess-win", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "t=2h11m both expired, now #1", offset: 2*time.Hour + 11*time.Minute, tool: "Agent", sessionID: "sess-win", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "t=2h12m now #2", offset: 2*time.Hour + 12*time.Minute, tool: "Agent", sessionID: "sess-win", model: "sonnet", isolation: "worktree", wantLane: 0},
				{name: "t=2h13m now #3 warns at lane 3", offset: 2*time.Hour + 13*time.Minute, tool: "Agent", sessionID: "sess-win", model: "opus", isolation: "worktree", wantLane: 3},
			},
		},
		{
			name:        "corrupt state file fails open and recovers cleanly",
			corruptInit: true,
			steps: []dispatchStep{
				{name: "1st dispatch after corrupt file fails open", tool: "Agent", sessionID: "sess-corrupt", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "2nd dispatch", tool: "Agent", sessionID: "sess-corrupt", model: "opus", isolation: "worktree", wantLane: 0},
				{name: "3rd dispatch warns after recovery", tool: "Agent", sessionID: "sess-corrupt", model: "opus", isolation: "worktree", wantLane: 3},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			xdg := t.TempDir()
			t.Setenv("XDG_STATE_HOME", xdg)

			if tc.corruptInit {
				statePath := dispatchImplementerStatePath()
				if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
					t.Fatalf("mkdir state dir: %v", err)
				}
				if err := os.WriteFile(statePath, []byte("{{{corrupt json\x00"), 0o644); err != nil {
					t.Fatalf("write corrupt state: %v", err)
				}
			}

			origNow := dispatchGuardNow
			t.Cleanup(func() { dispatchGuardNow = origNow })

			for _, step := range tc.steps {
				dispatchGuardNow = func() time.Time { return baseTime.Add(step.offset) }
				inJSON := makeDispatchInputJSON(t, step.tool, step.sessionID, step.model, step.isolation)
				stdout := runDispatchModelGuardWithStdin(t, inJSON)
				t.Run(step.name, func(t *testing.T) {
					assertNeonFanoutWarning(t, stdout, step.wantLane)
				})
			}
		})
	}
}

func TestDispatchModelGuard_HeldLockDoesNotStall(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	statePath := dispatchImplementerStatePath()
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(statePath+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := recordClaudeImplementer("s1", start); err == nil {
		t.Fatal("recordClaudeImplementer counted under a lock another process holds")
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a held lock stalled the dispatch for %v", took)
	}
}
