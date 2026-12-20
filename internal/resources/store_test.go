package resources_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/resources"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

func writeSkillDir(t *testing.T, dir, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: sample\ndescription: test\n---\n"+body+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "references", "guide.md"), []byte("companion "+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestEmptyStoreHasNoSideEffects(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nonexistent-resources")
	store, err := resources.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	items, err := store.List(t.Context(), "", "")
	if err != nil || len(items) != 0 {
		t.Fatalf("List on empty store: items=%+v err=%v", items, err)
	}
	prune, err := store.Prune(t.Context(), false, "", "", "")
	if err != nil || len(prune.Candidates) != 0 {
		t.Fatalf("Prune preview on empty store: %+v err=%v", prune, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("empty store query must not create directory %s: %v", dir, err)
	}
}

func TestAddDedupUpdateAndProvenance(t *testing.T) {
	store, err := resources.New(filepath.Join(t.TempDir(), "res"))
	if err != nil {
		t.Fatal(err)
	}
	skillA := writeSkillDir(t, filepath.Join(t.TempDir(), "skill-a"), "token-v1")
	skillB := writeSkillDir(t, filepath.Join(t.TempDir(), "skill-b"), "token-v1") // identical content, different source!

	r1, err := store.Add(t.Context(), resources.AddOptions{
		Type: resources.TypeSkill, Name: "api-review", FromPath: skillA,
		Purpose: "Review APIs", Origin: "repo-a", License: "MIT",
	})
	if err != nil || r1.Version != 1 || r1.Deduplicated {
		t.Fatalf("first add: %+v err=%v", r1, err)
	}

	// Second resource with identical content shares immutable object while preserving provenance.
	r2, err := store.Add(t.Context(), resources.AddOptions{
		Type: resources.TypeSkill, Name: "api-review-copy", FromPath: skillB,
		Purpose: "Copy with own provenance", Origin: "repo-b", License: "Apache-2.0",
	})
	if err != nil || r2.Version != 1 || !r2.Deduplicated || r2.SHA256 != r1.SHA256 {
		t.Fatalf("deduplicated add: %+v err=%v", r2, err)
	}

	// Updating with identical content does NOT create a hollow v2.
	noChange, err := store.Update(t.Context(), resources.UpdateOptions{
		ID: r1.ID, FromPath: skillA, IfVersion: 1,
	})
	if err != nil || !noChange.NoChange || noChange.Version != 1 {
		t.Fatalf("identical update should not create hollow version: %+v err=%v", noChange, err)
	}

	// Updating with new content bumps version to 2.
	skillV2 := writeSkillDir(t, filepath.Join(t.TempDir(), "skill-v2"), "token-v2")
	u2, err := store.Update(t.Context(), resources.UpdateOptions{
		ID: r1.ID, FromPath: skillV2, IfVersion: 1, Origin: "repo-a-v2",
	})
	if err != nil || u2.Version != 2 || u2.SHA256 == r1.SHA256 {
		t.Fatalf("v2 update: %+v err=%v", u2, err)
	}

	// Stale if-version is rejected.
	if _, err := store.Update(t.Context(), resources.UpdateOptions{
		ID: r1.ID, FromPath: skillA, IfVersion: 1,
	}); !errors.Is(err, resources.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict for stale if-version, got %v", err)
	}

	// Provenance of r2 remains independent.
	insp, err := store.Inspect(t.Context(), r2.ID, 1, "", "")
	if err != nil || !insp.IntegrityOK || insp.SelectedVersion.Provenance.Origin != "repo-b" || insp.SelectedVersion.Provenance.License != "Apache-2.0" {
		t.Fatalf("provenance lost on dedup resource: %+v err=%v", insp, err)
	}

	// Filter list by type and query.
	found, err := store.List(t.Context(), resources.TypeSkill, "copy")
	if err != nil || len(found) != 1 || found[0].ID != r2.ID {
		t.Fatalf("filtered list: %+v err=%v", found, err)
	}
}

func TestSecurityRejectionsAndCorruptionDiagnosis(t *testing.T) {
	store, err := resources.New(filepath.Join(t.TempDir(), "res"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Reject symlink inside skill directory.
	symSkill := writeSkillDir(t, filepath.Join(t.TempDir(), "sym-skill"), "ok")
	if err := os.Symlink("/etc/hosts", filepath.Join(symSkill, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "bad-sym", FromPath: symSkill}); err == nil {
		t.Fatal("expected symlink inside skill to be rejected")
	}

	// 2. Reject MCP containing embedded credentials in URL or args.
	badMCP := filepath.Join(t.TempDir(), "bad-mcp.json")
	if err := os.WriteFile(badMCP, []byte(`{"schema_version":1,"servers":{"docs":{"transport":"http","url":"https://user:secret@example.com/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeMCP, Name: "bad-mcp", FromPath: badMCP}); err == nil {
		t.Fatal("expected credential-bearing MCP URL to be rejected")
	}

	// 3. Valid MCP without secrets succeeds.
	goodMCP := filepath.Join(t.TempDir(), "good-mcp.json")
	if err := os.WriteFile(goodMCP, []byte(`{"schema_version":1,"servers":{"docs":{"transport":"stdio","command":"/bin/sh","args":["-c","echo ok"],"env_vars":["DOCS_API_TOKEN"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	added, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeMCP, Name: "good-mcp", FromPath: goodMCP})
	if err != nil || added.Version != 1 {
		t.Fatalf("valid MCP add failed: %+v err=%v", added, err)
	}

	// 4. Tamper with stored immutable object -> ReadFiles and Inspect diagnose corruption.
	objFile := filepath.Join(store.Dir(), "objects", added.SHA256, "mcp.json")
	if err := os.WriteFile(objFile, []byte(`{"schema_version":1,"servers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.ReadFiles(t.Context(), added.ID, 1); !errors.Is(err, resources.ErrCorruptStore) {
		t.Fatalf("expected ErrCorruptStore after tampering, got %v", err)
	}
	insp, err := store.Inspect(t.Context(), added.ID, 1, "", "")
	if err != nil || insp.IntegrityOK || insp.IntegrityError == "" {
		t.Fatalf("expected Inspect to diagnose tampered object, got %+v err=%v", insp, err)
	}
}

func TestConcurrentUpdatesNeverLoseWrites(t *testing.T) {
	store, err := resources.New(filepath.Join(t.TempDir(), "res"))
	if err != nil {
		t.Fatal(err)
	}
	baseFile := filepath.Join(t.TempDir(), "inst.md")
	if err := os.WriteFile(baseFile, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	added, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeInstructions, Name: "conc", FromPath: baseFile})
	if err != nil {
		t.Fatal(err)
	}

	// 8 concurrent writers all trying to update from --if-version 1:
	// exactly ONE must succeed and 7 must receive ErrVersionConflict.
	const workers = 8
	var wg sync.WaitGroup
	var succeeded, conflicted atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			f := filepath.Join(t.TempDir(), fmt.Sprintf("v2-%d.md", n))
			_ = os.WriteFile(f, []byte(fmt.Sprintf("content-%d", n)), 0o600)
			_, err := store.Update(t.Context(), resources.UpdateOptions{
				ID: added.ID, FromPath: f, IfVersion: 1,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, resources.ErrVersionConflict):
				conflicted.Add(1)
			default:
				t.Errorf("unexpected concurrent update error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if succeeded.Load() != 1 || conflicted.Load() != workers-1 {
		t.Fatalf("concurrent optimistic lock: succeeded=%d conflicted=%d", succeeded.Load(), conflicted.Load())
	}
}

func TestRemoveAndPruneProtectSharedAndReferencedObjects(t *testing.T) {
	base := t.TempDir()
	store, err := resources.New(filepath.Join(base, "res"))
	if err != nil {
		t.Fatal(err)
	}
	instancesDir := filepath.Join(base, "instances")
	runsDir := filepath.Join(base, "runs")

	// Two resources sharing the same content digest + one unique resource.
	sharedSrc := writeSkillDir(t, filepath.Join(base, "shared"), "shared-body")
	uniqueSrc := writeSkillDir(t, filepath.Join(base, "unique"), "unique-body")
	a, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "shared-a", FromPath: sharedSrc})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "shared-b", FromPath: sharedSrc})
	if err != nil {
		t.Fatal(err)
	}
	u, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "unique-u", FromPath: uniqueSrc})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an Instance referencing unique-u -> remove --apply must be blocked!
	instDir := filepath.Join(instancesDir, "dev")
	if err := os.MkdirAll(instDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "instance.json"), []byte(fmt.Sprintf(`{"name":"dev","resource_refs":[{"id":%q,"version":1,"sha256":%q}]}`, u.ID, u.SHA256)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remove(t.Context(), u.ID, true, 1, instancesDir, runsDir); !errors.Is(err, resources.ErrInUse) {
		t.Fatalf("expected ErrInUse when instance references resource, got %v", err)
	}

	// Unbind instance, then remove shared-a and unique-u.
	if err := os.RemoveAll(instDir); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remove(t.Context(), a.ID, true, 1, instancesDir, runsDir); err != nil {
		t.Fatalf("remove shared-a: %v", err)
	}
	if _, err := store.Remove(t.Context(), u.ID, true, 1, instancesDir, runsDir); err != nil {
		t.Fatalf("remove unique-u: %v", err)
	}

	// Prune preview must offer unique-u's object for deletion and PROTECT shared-a/shared-b's shared object!
	preview, err := store.Prune(t.Context(), false, "", instancesDir, runsDir)
	if err != nil {
		t.Fatalf("prune preview: %v", err)
	}
	if len(preview.Candidates) != 1 || preview.Candidates[0].SHA256 != u.SHA256 {
		t.Fatalf("expected only unique-u object as prune candidate, got %+v", preview)
	}
	// Stale preview digest must be rejected!
	if _, err := store.Prune(t.Context(), true, "stale-digest", instancesDir, runsDir); !errors.Is(err, resources.ErrPreviewStale) {
		t.Fatalf("expected ErrPreviewStale for mismatched preview digest, got %v", err)
	}

	// Apply with exact preview digest deletes unique-u's object while keeping shared-b intact!
	applied, err := store.Prune(t.Context(), true, preview.PreviewDigest, instancesDir, runsDir)
	if err != nil || !applied.Applied || applied.FreedBytes == 0 {
		t.Fatalf("prune apply: %+v err=%v", applied, err)
	}
	if _, _, _, err := store.ReadFiles(t.Context(), b.ID, 1); err != nil {
		t.Fatalf("shared-b must remain intact after removing shared-a and pruning: %v", err)
	}
}

func TestResourceObjectRejectsHardlinkedContent(t *testing.T) {
	store, err := resources.New(filepath.Join(t.TempDir(), "library"))
	if err != nil {
		t.Fatal(err)
	}
	dir := writeSkillDir(t, filepath.Join(t.TempDir(), "demo"), "valid bytes")
	added, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "demo", FromPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	obj := filepath.Join(store.Dir(), "objects", added.SHA256, "SKILL.md")
	if err := os.Link(obj, filepath.Join(t.TempDir(), "alias")); err != nil {
		t.Fatal(err)
	}
	if _, _, files, err := store.ReadFiles(t.Context(), added.ID, 1); !errors.Is(err, resources.ErrCorruptStore) || files != nil {
		t.Fatalf("expected a corrupt object, got files=%v err=%v", files, err)
	}
}

func TestReferencesProtectVersionsAndIncompleteScans(t *testing.T) {
	base := t.TempDir()
	store, err := resources.New(filepath.Join(base, "resources"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "versioned", FromPath: writeSkillDir(t, filepath.Join(base, "one"), "initial")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Update(t.Context(), resources.UpdateOptions{ID: first.ID, IfVersion: 1, FromPath: writeSkillDir(t, filepath.Join(base, "two"), "changed")})
	if err != nil {
		t.Fatal(err)
	}
	instances, runs := filepath.Join(base, "instances"), filepath.Join(base, "runs")
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"config.json", "instance.json"} {
		config := filepath.Join(instances, "dev", file)
		write(config, fmt.Sprintf(`{"name":"dev","resource_refs":[{"id":%q,"version":1,"sha256":%q}]}`, first.ID, first.SHA256))
		if preview, err := store.Remove(t.Context(), first.ID, false, 2, instances, runs); err != nil || len(preview.BlockedBy) != 1 || preview.BlockedBy[0] != "dev" {
			t.Fatalf("missed old instance binding in %s: %+v %v", file, preview, err)
		}
		if _, err := store.Remove(t.Context(), first.ID, true, 2, instances, runs); !errors.Is(err, resources.ErrInUse) {
			t.Fatalf("removed pinned resource: %v", err)
		}
		write(config, "{")
		if _, err := store.Remove(t.Context(), first.ID, true, 2, instances, runs); err == nil {
			t.Fatal("malformed instance allowed deletion")
		}
		if err := os.Remove(config); err != nil {
			t.Fatal(err)
		}
	}
	run := filepath.Join(runs, "audit", "run.json")
	write(run, fmt.Sprintf(`{"status":"completed","plan_state":{"archives":[{"pinned_resources":[{"id":%q,"version":1}]}]}}`, first.ID))
	if _, err := store.Remove(t.Context(), first.ID, true, 2, instances, runs); err != nil {
		t.Fatal(err)
	}
	plan, err := store.Prune(t.Context(), false, "", instances, runs)
	if err != nil || len(plan.Candidates) != 1 || plan.Candidates[0].SHA256 != second.SHA256 {
		t.Fatalf("old version must survive: %+v %v", plan, err)
	}
	for _, raw := range []string{"{", "null", `{"resource_refs":42}`, `{"pinned_resources":[{"id":""}]}`, `{"resource_refs":[],"resource_refs":[]}`} {
		write(run, raw)
		preview, err := store.Prune(t.Context(), false, "", instances, runs)
		if err != nil || len(preview.Candidates) > 0 || len(preview.Scope.ScanErrors) == 0 {
			t.Fatalf("unsafe preview for %q: %+v %v", raw, preview, err)
		}
		if _, err := store.Prune(t.Context(), true, "", instances, runs); err == nil {
			t.Fatalf("accepted incomplete scan for %q", raw)
		}
	}
	if err := os.Remove(run); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", run); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Prune(t.Context(), true, "", instances, runs); err == nil {
		t.Fatal("followed broken symlink")
	}
	if err := os.Remove(run); err != nil {
		t.Fatal(err)
	}
	if now, err := store.Prune(t.Context(), false, "", instances, runs); err != nil || len(now.Candidates) != 2 {
		t.Fatalf("objects lost after refused prune: %+v %v", now, err)
	}
}

func TestPruneDoesNotDeleteUnknownDirectories(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "resources")
	store, err := resources.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(t.Context(), resources.AddOptions{Type: resources.TypeSkill, Name: "demo", FromPath: writeSkillDir(t, filepath.Join(base, "source"), "skill")}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "objects", "manual-backup")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	preview, err := store.Prune(t.Context(), false, "", "", "")
	if err != nil || len(preview.Candidates) > 0 {
		t.Fatalf("offered unknown directory for deletion: %+v %v", preview, err)
	}
	if _, err := store.Prune(t.Context(), true, preview.PreviewDigest, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
}

// A stale editor must never win an update after removal, GC and re-registration.
func TestPrunePreservesVersionFenceAndOnlyLiveHistory(t *testing.T) {
	for _, pin := range []bool{false, true} {
		t.Run(fmt.Sprintf("version1_pinned_%t", pin), func(t *testing.T) {
			base := t.TempDir()
			store, err := resources.New(filepath.Join(base, "resources"))
			if err != nil {
				t.Fatal(err)
			}
			one := writeSkillDir(t, filepath.Join(base, "one"), "one")
			two := writeSkillDir(t, filepath.Join(base, "two"), "two")
			input := resources.AddOptions{Type: resources.TypeSkill, Name: "stable", FromPath: one}
			first, err := store.Add(t.Context(), input)
			if err != nil {
				t.Fatal(err)
			}
			stale := resources.UpdateOptions{ID: first.ID, IfVersion: 1, FromPath: two}
			if _, err := store.Update(t.Context(), stale); err != nil {
				t.Fatal(err)
			}
			runs := filepath.Join(base, "runs")
			if pin {
				dir := filepath.Join(runs, "example")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte(`{"pinned_resources":[{"id":"skill/stable","version":1}]}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.Remove(t.Context(), first.ID, true, 2, "", runs); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				preview, err := store.Prune(t.Context(), false, "", "", runs)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = store.Prune(t.Context(), true, preview.PreviewDigest, "", runs); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = store.Inspect(t.Context(), first.ID, 2, "", runs); !errors.Is(err, resources.ErrNotFound) {
				t.Errorf("pruned v2 is still visible: %v", err)
			}
			next, err := store.Add(t.Context(), input)
			if err != nil || next.Version != 3 {
				t.Errorf("unexpected version after re-adding %d, %v", next.Version, err)
			}
			if _, err = store.Update(t.Context(), stale); !errors.Is(err, resources.ErrVersionConflict) {
				t.Errorf("stale v1 update after prune: %v", err)
			}
			info, err := store.Inspect(t.Context(), first.ID, 0, "", runs)
			if err != nil {
				t.Fatal(err)
			}
			_, firstPresent := info.Entry.Version(1)
			_, secondPresent := info.Entry.Version(2)
			if firstPresent != pin || secondPresent || !info.IntegrityOK || len(info.References) != 0 {
				t.Errorf("unexpected version history or references for v3: v1=%t, v2=%t, refs=%v", firstPresent, secondPresent, info.References)
			}
		})
	}
}

func TestResourceReadsRespectLockCancellationAndIdentity(t *testing.T) {
	dir := t.TempDir()
	store, err := resources.New(filepath.Join(dir, "library"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Add(t.Context(), resources.AddOptions{
		Type: resources.TypeSkill, Name: "demo", FromPath: writeSkillDir(t, filepath.Join(dir, "demo"), "text"),
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.Dir(), ".resources.lock")
	lock, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := hostfs.Lock(lock, hostfs.Exclusive); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	// Bound the regression if a blocking Flock is ever reintroduced.
	stop := time.AfterFunc(3*time.Second, func() { lock.Close() })
	defer stop.Stop()
	if _, err := store.List(ctx, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read bypassed the writer or ignored cancellation: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(t.Context(), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(t.Context(), "", ""); err == nil {
		t.Fatal("accepted public lock")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(t.Context(), "", ""); err == nil {
		t.Fatal("accepted linked lock")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(t.Context(), "", ""); !errors.Is(err, resources.ErrCorruptStore) {
		t.Fatalf("read index without lock: %v", err)
	}
}
