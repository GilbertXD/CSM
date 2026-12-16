package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewExternalScriptDrift(t *testing.T) {
	f := newForumFixture(t, true, nil, 0)
	script := filepath.Join(t.TempDir(), "external.py")
	if err := os.WriteFile(script, []byte("raise SystemExit(0)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.checksFile)
	if err != nil {
		t.Fatal(err)
	}
	spec := strings.Replace(string(raw), "check_forum.py", script, 1)
	f.checksFile = writeResponseFile(t, spec)
	a := f.startForum(10, "script-drift")
	if a.Interrupt.Kind != "review_required" {
		t.Fatal(a.Interrupt)
	}
	if err := os.WriteFile(script, []byte("raise SystemExit(42)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if e, ok := exec.Command("python3", "-B", script).Run().(*exec.ExitError); !ok || e.ExitCode() != 42 {
		t.Fatal("control failed")
	}
	plan, _ := json.Marshal(f.p)
	// The same argv must invalidate the whole verifier node and its per-check cache.
	changed := spec
	b := f.resume(10, a, "replan", "--plan-file", writeResponseFile(t, string(plan)), "--verify-spec", writeResponseFile(t, changed))
	if b.Interrupt.Kind == "review_required" || len(b.Checks) < 3 || b.Checks[2].ID != "forum-flow" || b.Checks[2].Passed == nil || *b.Checks[2].Passed {
		t.Fatalf("changed script reused: %+v %+v", b.Interrupt, b.Checks)
	}
}
