package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/resources"
)

func TestResourcesCLILifecycleAndPrecedence(t *testing.T) {
	binary := buildCSM(t)
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)

	resDir := filepath.Join(t.TempDir(), "res-store")
	t.Setenv("CSM_RESOURCES_DIR", resDir)

	// 1. Empty store list returns empty array without creating directory.
	var listRes struct {
		ResourcesDir string               `json:"resources_dir"`
		Resources    []resources.ListItem `json:"resources"`
	}
	runProcessDiscovery(t, binary, 0, &listRes, "resources", "list")
	if len(listRes.Resources) != 0 {
		t.Fatalf("expected empty list, got %+v", listRes.Resources)
	}
	if _, err := os.Stat(resDir); !os.IsNotExist(err) {
		t.Fatalf("empty list must not create %s", resDir)
	}

	// 2. Add a skill resource.
	skillDir := filepath.Join(t.TempDir(), "api-review")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: api-review\ndescription: Review APIs\n---\nCheck contracts.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var added resources.AddResult
	runProcessDiscovery(t, binary, 0, &added, "resources", "add", "--type", "skill", "--name", "api-review", "--from", skillDir, "--purpose", "API review")
	if added.ID != "skill/api-review" || added.Version != 1 || added.SHA256 == "" {
		t.Fatalf("unexpected add result: %+v", added)
	}

	// 3. CLI --resources-dir overrides CSM_RESOURCES_DIR.
	altDir := filepath.Join(t.TempDir(), "alt-res")
	var altList struct {
		Resources []resources.ListItem `json:"resources"`
	}
	runProcessDiscovery(t, binary, 0, &altList, "resources", "list", "--resources-dir", altDir)
	if len(altList.Resources) != 0 {
		t.Fatalf("--resources-dir should override CSM_RESOURCES_DIR, got %+v", altList.Resources)
	}

	// 4. Inspect shows redacted content, provenance, and scan scope.
	var insp resources.InspectResult
	runProcessDiscovery(t, binary, 0, &insp, "resources", "inspect", "skill/api-review")
	if !insp.IntegrityOK || insp.SelectedVersion.Version != 1 || insp.RedactedContent["SKILL.md"] == "" {
		t.Fatalf("unexpected inspect: %+v", insp)
	}

	// 5. Update with --if-version 1 succeeds, stale --if-version 1 fails.
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: api-review\ndescription: Review APIs\n---\nCheck contracts v2.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var updated resources.AddResult
	runProcessDiscovery(t, binary, 0, &updated, "resources", "update", "skill/api-review", "--from", skillDir, "--if-version", "1")
	if updated.Version != 2 {
		t.Fatalf("expected version 2, got %+v", updated)
	}
	var staleErr map[string]any
	runProcessDiscovery(t, binary, 1, &staleErr, "resources", "update", "skill/api-review", "--from", skillDir, "--if-version", "1")

	var brief map[string]any
	runProcessDiscovery(t, binary, 0, &brief, "resources", "inspect", "skill/api-review", "--version", "1", "--brief")
	if brief["id"] != insp.Entry.ID || brief["current_version"] != float64(2) || brief["version"] != float64(1) ||
		brief["sha256"] != insp.SelectedVersion.SHA256 || brief["integrity_ok"] != true || brief["reference_count"] != float64(0) ||
		brief["scope"] == nil || brief["entry"] != nil || brief["redacted_content"] != nil || brief["selected_version"] != nil {
		t.Fatalf("unexpected brief inspect: %+v", brief)
	}
	var active resources.PruneResult
	runProcessDiscovery(t, binary, 0, &active, "resources", "prune")
	if len(active.Skipped) != 2 || !strings.Contains(active.Note, "No unreferenced") {
		t.Fatalf("unexpected active preview: %+v", active)
	}
	for _, obj := range active.Skipped {
		label := "skill/api-review@v2"
		if obj.SHA256 == insp.SelectedVersion.SHA256 {
			label = "skill/api-review@v1"
		}
		if !strings.Contains(obj.Reason, label) {
			t.Fatalf("missing owner %s in %+v", label, obj)
		}
	}

	// 6. Remove preview does not delete; --apply removes visibility.
	var rmPreview resources.RemoveResult
	runProcessDiscovery(t, binary, 0, &rmPreview, "resources", "remove", "skill/api-review")
	if rmPreview.Applied || !strings.Contains(rmPreview.Note, "--if-version 2") {
		t.Fatalf("remove without --apply must be preview only")
	}
	var rmApply resources.RemoveResult
	runProcessDiscovery(t, binary, 0, &rmApply, "resources", "remove", "skill/api-review", "--apply")
	if !rmApply.Applied {
		t.Fatalf("remove --apply should succeed: %+v", rmApply)
	}

	// 7. Prune preview then apply with matching preview digest.
	var prunePreview resources.PruneResult
	runProcessDiscovery(t, binary, 0, &prunePreview, "resources", "prune")
	if prunePreview.Applied || len(prunePreview.Candidates) != 2 || !strings.Contains(prunePreview.Note, "--preview-digest") {
		t.Fatalf("expected 2 unreferenced objects (v1 & v2), got %+v", prunePreview)
	}
	var pruneApply resources.PruneResult
	runProcessDiscovery(t, binary, 0, &pruneApply, "resources", "prune", "--apply", "--preview-digest", prunePreview.PreviewDigest)
	if !pruneApply.Applied || pruneApply.FreedBytes == 0 {
		t.Fatalf("prune --apply failed: %+v", pruneApply)
	}
}

func TestResourceCLIRejectsInvalidSourcesAndAmbiguousCleanup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("CSM_RESOURCES_DIR", filepath.Join(root, "store"))
	t.Setenv("CSM_STATE_DIR", filepath.Join(root, "runs"))
	useEmptyCLIConfig(t)
	call := func(code int, args ...string) map[string]any {
		t.Helper()
		var stdout, stderr bytes.Buffer
		got := Run(t.Context(), append([]string{"resources"}, args...), &stdout, &stderr)
		var out map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || got != code {
			t.Fatalf("%v: exit %d want %d: %.480s %.190s", args, got, code, stdout.String(), stderr.String())
		}
		return out
	}
	for _, tc := range []struct{ kind, name, text string }{
		{"skill", "SKILL.md", "no metadata"},
		{"rules", "instructions.json", "{}"},
		{"rules", "binary.txt", string([]byte{255})},
		{"rules", "large.md", strings.Repeat("a", 256*1024+1)},
		{"rules", ".hidden.md", "a rule"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.text), 0600); err != nil {
			t.Fatal(err)
		}
		call(1, "add", "--type", tc.kind, "--name", "rejected", "--from", dir)
	}
	if out := call(0, "list"); len(out["resources"].([]any)) != 0 {
		t.Fatal(out)
	}
	rule := filepath.Join(root, "accepted.md")
	if err := os.WriteFile(rule, []byte("name all public functions"), 0600); err != nil {
		t.Fatal(err)
	}
	call(0, "add", "--type", "rules", "--name", "api", "--from", rule)
	call(0, "update", "rules/api", "--if-version", "1", "--from", rule)
	call(1, "remove", "rules/api", "--apply", "--state-dir", "")
	call(1, "remove", "rules/api", "--apply", "--instances-dir", "")
	call(1, "remove", "rules/api", "--apply", "--if-version", "0")
	if out := call(0, "inspect", "rules/api"); out["integrity_ok"] != true {
		t.Fatal(out)
	}
	preview := call(0, "remove", "rules/api")
	removed := call(0, "remove", "rules/api", "--apply", "--if-version", "1")
	if preview["preview_digest"] != removed["preview_digest"] {
		t.Fatal("remove preview changed")
	}
	call(1, "prune", "--apply", "--state-dir", "")
	call(1, "prune", "--apply", "--preview-digest", "")
	preview = call(0, "prune")
	if len(preview["candidates"].([]any)) != 1 {
		t.Fatal(preview)
	}
	call(0, "prune", "--apply", "--preview-digest", preview["preview_digest"].(string))
}
