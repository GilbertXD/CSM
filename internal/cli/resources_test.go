package cli

import (
	"os"
	"path/filepath"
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

	// 6. Remove preview does not delete; --apply removes visibility.
	var rmPreview resources.RemoveResult
	runProcessDiscovery(t, binary, 0, &rmPreview, "resources", "remove", "skill/api-review")
	if rmPreview.Applied {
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
	if prunePreview.Applied || len(prunePreview.Candidates) != 2 {
		t.Fatalf("expected 2 unreferenced objects (v1 & v2), got %+v", prunePreview)
	}
	var pruneApply resources.PruneResult
	runProcessDiscovery(t, binary, 0, &pruneApply, "resources", "prune", "--apply", "--preview-digest", prunePreview.PreviewDigest)
	if !pruneApply.Applied || pruneApply.FreedBytes == 0 {
		t.Fatalf("prune --apply failed: %+v", pruneApply)
	}
}
