package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/resources"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type capProbe struct {
	*planProbe
	caps      executor.Capabilities
	onExecute func(executor.ExecuteRequest)
}

func (c *capProbe) Capabilities() executor.Capabilities { return c.caps }

func (c *capProbe) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	if c.onExecute != nil {
		c.onExecute(req)
	}
	req.Resources = executor.ManagedResources{}
	return c.planProbe.Execute(ctx, req)
}

func callWithManagedResources(t *testing.T, probe *planProbe, caps executor.Capabilities, onExecute func(executor.ExecuteRequest), code int, args ...string) planView {
	t.Helper()
	reg := registry.New()
	registration := fake.Registration()
	origCheck := registration.Check
	registration.Capabilities = caps
	registration.Check = func(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
		req.Resources = executor.ManagedResources{}
		return origCheck(ctx, req)
	}
	cp := &capProbe{planProbe: probe, caps: caps, onExecute: onExecute}
	registration.Build = func(json.RawMessage, registry.BuildOptions) (executor.Executor, error) { return cp, nil }
	if err := reg.Register(registration); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	got := RunWithRegistry(t.Context(), reg, args, &out, &diag)
	if got != code {
		t.Fatalf("%v: code %d, want %d: %.5000s, %.1000s", args, got, code, out.String(), diag.String())
	}
	var v planView
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func writeJSONTemp(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPlanV1StrictlyRejectsResourceRefs(t *testing.T) {
	f := newPlanFixture(t)
	f.p.Version = 1
	f.p.Tasks[0].ResourceRefs = []workflow.ResourceRef{{ID: "skill/extra", Version: 1}}
	planFile := writeJSONTemp(t, f.p)
	resDir := filepath.Join(t.TempDir(), "res")
	t.Setenv("CSM_RESOURCES_DIR", resDir)
	f.call(1, "run", "--plan", planFile, "--workspace", f.repo, "--verify-spec", "testdata/orchestration/checks.json", "--dry-run")
}

// T05 + T06:
// - Empty resource store -> add skill/extra-review (v1 with random marker & companion file)
// - Two Builder tasks (api, ui) share the SAME Instance; ONLY api binds skill/extra-review.
// - Verify api gets the extra skill + companion file; ui gets NO extra skill; Instance & repo unchanged.
// - Pause at external review -> update skill/extra-review to v2, then remove & prune globally!
// - Resume the paused run -> succeeds using pinned v1 snapshot!
// - Start a NEW run referencing skill/extra-review -> fails (global resource removed)!
// - Tamper with pinned snapshot on a paused run -> fails before model dispatch!
func TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock(t *testing.T) {
	f := newPlanFixture(t)
	resDir := filepath.Join(t.TempDir(), "resources")
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("CSM_RESOURCES_DIR", resDir)
	t.Setenv("CSM_STATE_DIR", stateDir)

	caps := fake.Registration().Capabilities
	caps.SystemInstruction = true
	caps.ManagedRules = true
	caps.ManagedSkills = true
	caps.ManagedMCP = true
	// Inspect actual Execute requests observed by the probe safely across parallel workers!
	var resMu sync.Mutex
	var apiRes, uiRes executor.ManagedResources
	onExec := func(req executor.ExecuteRequest) {
		resMu.Lock()
		defer resMu.Unlock()
		if strings.Contains(req.Prompt, "Task ID: api\n") {
			apiRes = req.Resources
		} else {
			uiRes = req.Resources
		}
	}
	call := func(code int, args ...string) planView {
		return callWithManagedResources(t, f.probe, caps, onExec, code, args...)
	}

	// Create ONE shared Instance ("shared-dev") on executor fake.
	call(0, "instances", "create", "--name", "shared-dev", "--executor", "fake", "--instances-dir", f.instances)

	// Populate resource store from empty with skill/extra-review v1.
	resStore, err := resources.New(resDir)
	if err != nil {
		t.Fatal(err)
	}
	skillSrc := filepath.Join(t.TempDir(), "extra-review")
	if err := os.MkdirAll(filepath.Join(skillSrc, "references"), 0o700); err != nil {
		t.Fatal(err)
	}
	const markerV1 = "RANDOM-SKILL-MARKER-V1-88412"
	if err := os.WriteFile(filepath.Join(skillSrc, "SKILL.md"), []byte("---\nname: extra-review\ndescription: Task-only skill\n---\n"+markerV1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillSrc, "references", "checklist.md"), []byte("companion-"+markerV1), 0o600); err != nil {
		t.Fatal(err)
	}
	added, err := resStore.Add(t.Context(), resources.AddOptions{
		Type: resources.TypeSkill, Name: "extra-review", FromPath: skillSrc, Purpose: "Targeted task skill",
	})
	if err != nil || added.Version != 1 {
		t.Fatalf("add resource: %+v err=%v", added, err)
	}

	// Build Plan v2: BOTH tasks use Instance "shared-dev"; ONLY task "api" binds skill/extra-review@1.
	f.p.Version = 2
	for i := range f.p.Tasks[:2] {
		f.p.Tasks[i].Executor = ""
		f.p.Tasks[i].Instance = "shared-dev"
	}
	f.p.Tasks[0].ResourceRefs = []workflow.ResourceRef{{ID: "skill/extra-review", Version: 1}}
	f.p.Tasks[1].ResourceRefs = nil
	planFile := writeJSONTemp(t, f.p)

	// First verify that an executor WITHOUT ManagedSkills is blocked before dispatch!
	f.call(1, "run", "--run-id", "t05-blocked", "--plan", planFile, "--workspace", f.repo,
		"--instances-dir", f.instances, "--resources-dir", resDir, "--state-dir", stateDir,
		"--verify-spec", "testdata/orchestration/checks.json", "--dry-run")

	// Run Plan v2 -> pauses at external review (exit 10).
	paused := call(10, "run", "--run-id", "t05-run", "--plan", planFile, "--workspace", f.repo,
		"--instances-dir", f.instances, "--resources-dir", resDir, "--state-dir", stateDir,
		"--verify-spec", "testdata/orchestration/checks.json")
	if paused.Schema != 18 {
		t.Fatalf("Plan v2 should persist under storage schema 18, got %d", paused.Schema)
	}
	if paused.Interrupt == nil || paused.Interrupt.Kind != "review_required" {
		t.Fatalf("expected review_required pause, got %+v", paused.Interrupt)
	}
	// T05 assertions: api got extra-review + companion file; ui got NO extra skill!
	if _, ok := apiRes.SkillDigests["extra-review/SKILL.md"]; !ok {
		t.Fatalf("task api did not receive extra-review/SKILL.md: %+v", apiRes.SkillDigests)
	}
	if _, ok := apiRes.SkillDigests["extra-review/references/checklist.md"]; !ok {
		t.Fatalf("task api did not receive companion file: %+v", apiRes.SkillDigests)
	}
	if len(uiRes.SkillDigests) != 0 {
		t.Fatalf("control task ui must NOT receive extra-review skill: %+v", uiRes.SkillDigests)
	}
	// Verify pinned SKILL.md contains exact markerV1 in Run's private snapshot (not a symlink!).
	pinnedSkillPath := filepath.Join(apiRes.SkillsDir, "extra-review", "SKILL.md")
	info, err := os.Lstat(pinnedSkillPath)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("pinned skill must be a regular file snapshot, not symlink: %v", err)
	}
	body, err := os.ReadFile(pinnedSkillPath)
	if err != nil || !strings.Contains(string(body), markerV1) {
		t.Fatalf("pinned skill body mismatch: %q err=%v", string(body), err)
	}

	// T06: While run is paused, update global resource to v2, then remove globally!
	if err := os.WriteFile(filepath.Join(skillSrc, "SKILL.md"), []byte("---\nname: extra-review\ndescription: v2\n---\nMARKER-V2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upd, err := resStore.Update(t.Context(), resources.UpdateOptions{
		ID: "skill/extra-review", FromPath: skillSrc, IfVersion: 1,
	})
	if err != nil || upd.Version != 2 {
		t.Fatalf("update resource to v2: %+v err=%v", upd, err)
	}
	if _, err := resStore.Remove(t.Context(), "skill/extra-review", true, 2, f.instances, stateDir); err != nil {
		t.Fatalf("remove resource globally: %v", err)
	}
	// Trigger a targeted revision on task "api" while global resource is REMOVED:
	// the paused run MUST still execute using its pinned v1 snapshot!
	revised := call(10, "resume", "--run-id", "t05-run", "--interrupt-id", paused.Interrupt.ID,
		"--state-dir", stateDir, "--decision", "revise", "--target", "api",
		"--summary", "Minor revision", "--feedback", "Add revision note")
	if revised.Interrupt == nil || revised.Interrupt.Kind != "review_required" {
		t.Fatalf("expected paused run to revise using pinned v1 snapshot even after global removal, got %+v", revised)
	}
	// Confirm revised api execution STILL received the exact v1 snapshot!
	bodyAfter, err := os.ReadFile(filepath.Join(apiRes.SkillsDir, "extra-review", "SKILL.md"))
	if err != nil || !strings.Contains(string(bodyAfter), markerV1) {
		t.Fatalf("resumed run must keep pinned v1 content, got %q err=%v", string(bodyAfter), err)
	}

	// Approve to complete the run cleanly.
	done := call(0, "resume", "--run-id", "t05-run", "--interrupt-id", revised.Interrupt.ID,
		"--state-dir", stateDir, "--decision", "approve", "--summary", "Approved after revision")
	if done.Status != workflow.StatusCompleted {
		t.Fatalf("expected completed run, got %+v", done.Status)
	}

	// A brand-new run referencing the globally removed resource MUST fail preflight!
	call(1, "run", "--run-id", "t06-new-run", "--plan", planFile, "--workspace", f.repo,
		"--instances-dir", f.instances, "--resources-dir", resDir, "--state-dir", stateDir,
		"--verify-spec", "testdata/orchestration/checks.json", "--dry-run")

	// T06 Tamper check: start a new run with a fresh resource, pause, tamper with
	// the pinned Run snapshot on disk, then try to revise -> blocked BEFORE dispatch!
	added2, err := resStore.Add(t.Context(), resources.AddOptions{
		Type: resources.TypeSkill, Name: "tamper-test", FromPath: skillSrc,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.p.Tasks[0].ResourceRefs = []workflow.ResourceRef{{ID: added2.ID, Version: added2.Version}}
	planFile2 := writeJSONTemp(t, f.p)
	paused2 := call(10, "run", "--run-id", "t06-tamper", "--plan", planFile2, "--workspace", f.repo,
		"--instances-dir", f.instances, "--resources-dir", resDir, "--state-dir", stateDir,
		"--verify-spec", "testdata/orchestration/checks.json")
	// Tamper with the pinned skill file inside the Run's private snapshot!
	tamperTarget := filepath.Join(apiRes.SkillsDir, "tamper-test", "SKILL.md")
	if err := os.WriteFile(tamperTarget, []byte("TAMPERED CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	callsBefore := len(f.probe.calls)
	call(1, "resume", "--run-id", "t06-tamper", "--interrupt-id", paused2.Interrupt.ID,
		"--state-dir", stateDir, "--decision", "revise", "--target", "api",
		"--summary", "Rework", "--feedback", "Should be blocked by tamper")
	if len(f.probe.calls) != callsBefore {
		t.Fatalf("tampered snapshot must block BEFORE model dispatch (calls %d -> %d)", callsBefore, len(f.probe.calls))
	}
}

func TestSingleBuilderResourceRefDryRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	resDir := filepath.Join(t.TempDir(), "res")
	store, err := resources.New(resDir)
	if err != nil {
		t.Fatal(err)
	}
	instFile := filepath.Join(t.TempDir(), "inst.md")
	if err := os.WriteFile(instFile, []byte("Follow strict review guidelines."), 0o600); err != nil {
		t.Fatal(err)
	}
	added, err := store.Add(t.Context(), resources.AddOptions{
		Type: resources.TypeInstructions, Name: "strict-guide", FromPath: instFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	reg := registry.New()
	r := fake.Registration()
	origCheck := r.Check
	r.Capabilities.SystemInstruction = true
	r.Check = func(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
		req.Resources = executor.ManagedResources{}
		return origCheck(ctx, req)
	}
	if err := reg.Register(r); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunWithRegistry(t.Context(), reg, []string{
		"run", "--dry-run", "--task", "Check resource ref",
		"--builder-executor", "fake", "--workspace", ws, "--workspace-mode", "direct",
		"--resources-dir", resDir, "--resource-ref", added.ID + "@1",
		"--state-dir", filepath.Join(t.TempDir(), "runs"),
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("single-Builder --resource-ref dry-run failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out["ok"] != true || out["mode"] != "dry_run" {
		t.Fatalf("unexpected dry-run output: %s", stdout.String())
	}
}

func TestMixedResourceSources(t *testing.T) {
	store, err := resources.New(filepath.Join(t.TempDir(), "library"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	skill := filepath.Join(dir, "skills", "review")
	write(filepath.Join(skill, "SKILL.md"), "---\nname: review\ndescription: Review output\n---\nRead notes.\n")
	write(filepath.Join(skill, "notes.txt"), "identical")
	write(filepath.Join(dir, "skills", "ignored", "invalid"), "not selected")
	other := filepath.Join(dir, "other", "rule.md")
	write(other, "Apply the contract.")
	rule := filepath.Join(dir, "rules", "base-rule.md")
	write(rule, "Apply the contract.")
	mcp := filepath.Join(dir, "mcp.json")
	write(mcp, "{\"schema_version\":1,\"servers\":{\"probe\":{\"transport\":\"stdio\",\"command\":\"fixture\"}}}")
	input := instance.RunAssemblyInput{SkillsDir: filepath.Dir(skill), Skills: []string{"review"}, RulesDir: filepath.Dir(rule), MCPFile: mcp}
	refs := []workflow.ResourceRef{}
	for _, o := range []resources.AddOptions{
		{Type: resources.TypeSkill, Name: "review", FromPath: skill},
		{Type: resources.TypeRules, Name: "base", FromPath: other},
		{Type: resources.TypeMCP, Name: "probe", FromPath: mcp},
		{Type: resources.TypeMCP, Name: "also", FromPath: mcp},
	} {
		added, err := store.Add(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, workflow.ResourceRef{ID: added.ID})
	}
	out, pins, err := resolveAndStageResourceRefs(t.Context(), store, refs, nil, input, t.TempDir())
	if err != nil || len(pins) != len(refs) || out.Skills != nil {
		t.Fatalf("merge: %+v, %+v, %v", out, pins, err)
	}
	if _, err := os.Stat(filepath.Join(out.SkillsDir, "ignored")); !os.IsNotExist(err) {
		t.Fatalf("unselected skill copied: %v", err)
	}
	for _, src := range []string{out.MCPFile, filepath.Join(out.RulesDir, "base-rule.md"), filepath.Join(out.SkillsDir, "review", "notes.txt")} {
		if data, err := os.ReadFile(src); err != nil || len(data) == 0 {
			t.Fatalf("read %q: %v", src, err)
		}
	}
	check := func(in instance.RunAssemblyInput, expected []workflow.ResourceRef, match string) {
		t.Helper()
		if _, _, err := resolveAndStageResourceRefs(t.Context(), store, refs, expected, in, t.TempDir()); err == nil || !strings.Contains(err.Error(), match) {
			t.Fatalf("expected %q, got %v", match, err)
		}
	}
	pins[0].SHA256 = "short"
	check(input, pins, "changed between preflight")
	missing := input
	missing.Skills = []string{"absent"}
	check(missing, nil, "missing selected skill")
	write(rule, "Different rule")
	check(input, nil, "differing content")
	write(rule, "Apply the contract.")
	link := filepath.Join(dir, "linked.json")
	if err := os.Symlink(mcp, link); err != nil {
		t.Fatal(err)
	}
	badMCP := input
	badMCP.MCPFile = link
	check(badMCP, nil, "regular file")
	if err := os.Symlink(other, filepath.Join(skill, "link.md")); err != nil {
		t.Fatal(err)
	}
	check(input, nil, "regular")
}
