package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestInspectRepoAndCreateIsolatedWorktree(t *testing.T) {
	t.Setenv("GIT_DIR", "/inherited/gitdir")
	t.Setenv("GIT_INDEX_FILE", "/inherited/index")
	t.Setenv("GIT_AUTHOR_NAME", "Inherited Name")
	repo, _ := fixtureRepo(t)
	writeFile(t, repo, "tracked.txt", "unstaged\n")
	fixtureGit(t, repo, "mv", "original.txt", "renamed.txt")
	writeFile(t, repo, "untracked.txt", "untracked\n")
	subdir := filepath.Join(repo, "nested")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	before := fixtureGit(t, repo, "status", "--porcelain")
	info, err := InspectRepo(t.Context(), subdir)
	if err != nil || !info.IsGitRepo || info.RepoRoot != repo || info.BaseBranch != "main" ||
		info.BaseCommit != fixtureGit(t, repo, "rev-parse", "HEAD") || !info.MainRepoDirtyAtStart || info.MainRepoDirtyCount != 3 {
		t.Fatalf("InspectRepo = %+v, %v", info, err)
	}
	spec, err := CreateWorktree(t.Context(), repo, fixtureDir(t), "dirty-main", info.BaseCommit)
	if err != nil {
		t.Fatal(err)
	}
	assertFile(t, spec.WorktreePath, "tracked.txt", "base\n")
	assertFile(t, spec.WorktreePath, "original.txt", "rename this\n")
	assertAbsent(t, spec.WorktreePath, "renamed.txt")
	assertAbsent(t, spec.WorktreePath, "untracked.txt")
	writeFile(t, spec.WorktreePath, "tracked.txt", "worktree edit\n")
	checkpoint(t, spec, info.BaseCommit)
	assertFile(t, repo, "tracked.txt", "unstaged\n")
	assertFile(t, repo, "untracked.txt", "untracked\n")
	assertFile(t, repo, "renamed.txt", "rename this\n")
	if got := fixtureGit(t, repo, "status", "--porcelain"); got != before {
		t.Fatalf("main worktree status changed from %q to %q", before, got)
	}
	if got := fixtureGit(t, repo, "rev-parse", "HEAD"); got != info.BaseCommit {
		t.Fatalf("main HEAD changed to %s", got)
	}
}

func TestInspectRepoOutsideUnbornAndDetached(t *testing.T) {
	path := fixtureDir(t)
	info, err := InspectRepo(t.Context(), path)
	if err != nil || info.IsGitRepo {
		t.Fatalf("non-Git directory = %+v, %v", info, err)
	}
	fixtureGit(t, path, "init", "-q", "-b", "main")
	if _, err := InspectRepo(t.Context(), path); err == nil || !strings.Contains(err.Error(), "committed HEAD") {
		t.Fatalf("unborn repository error = %v", err)
	}
	repo, base := fixtureRepo(t)
	fixtureGit(t, repo, "switch", "--detach", "HEAD")
	info, err = InspectRepo(t.Context(), repo)
	if err != nil || !info.IsGitRepo || info.BaseBranch != "" || info.BaseCommit != base || info.MainRepoDirtyAtStart {
		t.Fatalf("detached repository = %+v, %v", info, err)
	}
}

func TestCreateWorktreeRejectsExistingPathOrBranch(t *testing.T) {
	repo, base := fixtureRepo(t)
	runDir := fixtureDir(t)
	writeFile(t, runDir, "worktree", "existing")
	if _, err := CreateWorktree(t.Context(), repo, runDir, "occupied", base); err == nil {
		t.Fatal("created a worktree over an existing target")
	}
	assertFile(t, runDir, "worktree", "existing")
	fixtureGit(t, repo, "branch", "csm/existing", base)
	runDir = fixtureDir(t)
	if _, err := CreateWorktree(t.Context(), repo, runDir, "existing", base); err == nil {
		t.Fatal("reused an existing branch")
	}
	assertAbsent(t, runDir, "worktree")
	if _, err := CreateWorktree(t.Context(), repo, runDir, "../unsafe", base); err == nil {
		t.Fatal("accepted an invalid run ID")
	}
}

func TestVerifyExclusiveStateRejectsBuilderGitOperations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, WorktreeSpec, string)
	}{
		{"commit", func(t *testing.T, spec WorktreeSpec, _ string) {
			fixtureGit(t, spec.WorktreePath, "commit", "--allow-empty", "-m", "Builder commit")
		}},
		{"amend", func(t *testing.T, spec WorktreeSpec, _ string) {
			fixtureGit(t, spec.WorktreePath, "commit", "--amend", "-m", "Builder amendment")
		}},
		{"branch switch", func(t *testing.T, spec WorktreeSpec, _ string) {
			fixtureGit(t, spec.WorktreePath, "checkout", "-b", "builder-branch")
		}},
		{"detached HEAD", func(t *testing.T, spec WorktreeSpec, _ string) {
			fixtureGit(t, spec.WorktreePath, "checkout", "--detach", "HEAD")
		}},
		{"reset", func(t *testing.T, spec WorktreeSpec, base string) {
			fixtureGit(t, spec.WorktreePath, "reset", "--hard", base)
		}},
		{"merge in progress", func(t *testing.T, spec WorktreeSpec, base string) {
			writeFile(t, spec.WorktreeGitDir, "MERGE_HEAD", base+"\n")
		}},
		{"rebase in progress", func(t *testing.T, spec WorktreeSpec, _ string) {
			if err := os.Mkdir(filepath.Join(spec.WorktreeGitDir, "rebase-merge"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"gitdir redirect", func(t *testing.T, spec WorktreeSpec, _ string) {
			writeFile(t, spec.WorktreePath, ".git", "gitdir: "+filepath.Join(spec.RepoRoot, ".git")+"\n")
		}},
		{"working directory redirect", func(t *testing.T, spec WorktreeSpec, _ string) {
			fixtureGit(t, spec.RepoRoot, "config", "extensions.worktreeConfig", "true")
			fixtureGit(t, spec.WorktreePath, "config", "--worktree", "core.worktree", spec.RepoRoot)
		}},
		{"gitfile symlink", func(t *testing.T, spec WorktreeSpec, _ string) {
			gitFile := filepath.Join(spec.WorktreePath, ".git")
			moved := filepath.Join(spec.RunDir, "saved-gitfile")
			if err := os.Rename(gitFile, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, gitFile); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, base := fixtureWorktree(t)
			writeFile(t, spec.WorktreePath, "tracked.txt", "checkpoint\n")
			cp := checkpoint(t, spec, base)
			tc.mutate(t, spec, base)
			assertGitViolation(t, VerifyExclusiveState(t.Context(), spec, cp.CommitSHA, false))
			_, err := CommitCheckpoint(t.Context(), spec, cp.CommitSHA, "must not absorb Git state")
			assertGitViolation(t, err)
		})
	}
}

func TestVerifyGitStateSnapshotRejectsRestoredHEAD(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, WorktreeSpec, string)
	}{
		{"commit then reset", func(t *testing.T, spec WorktreeSpec, base string) {
			fixtureGit(t, spec.WorktreePath, "commit", "--allow-empty", "-m", "temporary commit")
			fixtureGit(t, spec.WorktreePath, "reset", "--hard", base)
		}},
		{"reset to same head", func(t *testing.T, spec WorktreeSpec, base string) {
			fixtureGit(t, spec.WorktreePath, "reset", "--hard", base)
		}},
		{"detach then reattach", func(t *testing.T, spec WorktreeSpec, base string) {
			fixtureGit(t, spec.WorktreePath, "checkout", "--detach", base)
			fixtureGit(t, spec.WorktreePath, "checkout", spec.Branch)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, base := fixtureWorktree(t)
			before, err := CaptureGitState(t.Context(), spec, base)
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(t, spec, base)
			if err := VerifyExclusiveState(t.Context(), spec, base, true); err != nil {
				t.Fatal(err)
			}
			assertGitViolation(t, before.VerifyUnchanged(t.Context(), spec, base))
		})
	}
}

func TestCommitCheckpointAndDiff(t *testing.T) {
	spec, base := fixtureWorktree(t)
	before, err := CaptureGitState(t.Context(), spec, base)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, spec.WorktreePath, "tracked.txt", "edited\n")
	writeFile(t, spec.WorktreePath, "extra file.txt", "one\ntwo\n")
	assertGitViolation(t, VerifyExclusiveState(t.Context(), spec, base, true))
	if err := before.VerifyUnchanged(t.Context(), spec, base); err != nil {
		t.Fatal(err)
	}
	cp1 := checkpoint(t, spec, base)
	want1 := DiffStat{FilesChanged: 2, Insertions: 3, Deletions: 1, Files: []string{"extra file.txt", "tracked.txt"}}
	if cp1.ParentSHA != base || cp1.CommitSHA == base || cp1.EmptyDiff || !reflect.DeepEqual(cp1.DiffStat, want1) {
		t.Fatalf("first checkpoint = %+v, want diff %+v", cp1, want1)
	}
	identity := fixtureGit(t, spec.WorktreePath, "show", "-s", "--format=%an <%ae>|%cn <%ce>", cp1.CommitSHA)
	if identity != "CSM Checkpoint <csm@local>|CSM Checkpoint <csm@local>" {
		t.Fatalf("checkpoint identity = %q", identity)
	}

	renamed := "new\tname\n.txt"
	fixtureGit(t, spec.WorktreePath, "mv", "original.txt", renamed)
	writeFile(t, spec.WorktreePath, "binary.dat", "\x00\x01")
	cp2 := checkpoint(t, spec, cp1.CommitSHA)
	want2 := DiffStat{FilesChanged: 2, Files: []string{"binary.dat", renamed}}
	if cp2.ParentSHA != cp1.CommitSHA || !reflect.DeepEqual(cp2.DiffStat, want2) {
		t.Fatalf("second checkpoint = %+v, want diff %+v", cp2, want2)
	}
	empty := checkpoint(t, spec, cp2.CommitSHA)
	if !empty.EmptyDiff || empty.CommitSHA != cp2.CommitSHA || empty.ParentSHA != cp2.CommitSHA || empty.DiffStat.FilesChanged != 0 {
		t.Fatalf("empty checkpoint = %+v", empty)
	}
	diff, err := DiffBetween(t.Context(), spec, base, cp2.CommitSHA)
	wantAll := DiffStat{FilesChanged: 4, Insertions: 3, Deletions: 1, Files: []string{"binary.dat", "extra file.txt", renamed, "tracked.txt"}}
	if err != nil || !reflect.DeepEqual(diff.DiffStat, wantAll) || !strings.Contains(diff.Patch, "+edited\n") ||
		!strings.Contains(diff.Patch, "GIT binary patch") || !strings.Contains(diff.Patch, "rename from original.txt") {
		t.Fatalf("cumulative diff = %+v, %v", diff, err)
	}
}

func TestIsolatePythonCachePreservesOutputsAndTrackedChanges(t *testing.T) {
	spec, head := fixtureWorktree(t)
	dir := filepath.Join(spec.WorktreePath, "pkg", "__pycache__")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "tracked.pyc", "old")
	head = checkpoint(t, spec, head).CommitSHA
	for _, name := range []string{"tracked.pyc", "output.pyc", "data.txt", "db.cpython-314.pyc"} {
		writeFile(t, dir, name, "new")
	}
	writeFile(t, spec.WorktreePath, "fixture.pyc", "fixture")
	count, err := IsolatePythonCache(t.Context(), spec, []string{"pkg/__pycache__/output.pyc"})
	if err != nil || count != 1 {
		t.Fatalf("isolated %d files: %v", count, err)
	}
	archive, err := filepath.Glob(filepath.Join(spec.RunDir, "python-cache-*"))
	if err != nil || len(archive) != 1 {
		t.Fatalf("missing archive: %v %v", archive, err)
	}
	assertFile(t, archive[0], "pkg/__pycache__/db.cpython-314.pyc", "new")
	assertAbsent(t, dir, "db.cpython-314.pyc")
	cp := checkpoint(t, spec, head)
	for _, name := range []string{"tracked.pyc", "output.pyc", "data.txt"} {
		if got := fixtureGit(t, spec.WorktreePath, "show", cp.CommitSHA+":pkg/__pycache__/"+name); got != "new" {
			t.Fatal(name, got)
		}
	}
	assertFile(t, spec.WorktreePath, "fixture.pyc", "fixture")
}

func TestRollbackPreservesIgnoredFilesAndResetsCode(t *testing.T) {
	spec, base := fixtureWorktree(t)
	writeFile(t, spec.WorktreePath, "tracked.txt", "cp-001\n")
	one := checkpoint(t, spec, base)
	writeFile(t, spec.WorktreePath, "tracked.txt", "cp-002\n")
	writeFile(t, spec.WorktreePath, "added.txt", "later file\n")
	two := checkpoint(t, spec, one.CommitSHA)
	fixtureGit(t, spec.WorktreePath, "tag", "-a", "-m", "release", "annotated", base)
	tag := fixtureGit(t, spec.WorktreePath, "rev-parse", "annotated")
	if err := Rollback(t.Context(), spec, tag, two.CommitSHA); err == nil {
		t.Fatal("accepted an annotated tag SHA as a rollback commit")
	}
	if err := VerifyExclusiveState(t.Context(), spec, two.CommitSHA, true); err != nil {
		t.Fatal(err)
	}
	writeFile(t, spec.WorktreePath, "untracked.txt", "discard\n")
	writeFile(t, spec.WorktreePath, "keep.ignored", "keep\n")
	writeFile(t, spec.WorktreePath, "tracked.txt", "unstaged\n")
	if err := Rollback(t.Context(), spec, one.CommitSHA, two.CommitSHA); err != nil {
		t.Fatal(err)
	}
	assertFile(t, spec.WorktreePath, "tracked.txt", "cp-001\n")
	assertFile(t, spec.WorktreePath, "keep.ignored", "keep\n")
	assertAbsent(t, spec.WorktreePath, "added.txt")
	assertAbsent(t, spec.WorktreePath, "untracked.txt")
	if err := Rollback(t.Context(), spec, base, one.CommitSHA); err != nil {
		t.Fatal(err)
	}
	assertFile(t, spec.WorktreePath, "tracked.txt", "base\n")
	assertFile(t, spec.WorktreePath, "keep.ignored", "keep\n")
}

func TestCleanupOnlyRemovesRegisteredManagedWorktree(t *testing.T) {
	spec, base := fixtureWorktree(t)
	main := spec
	main.RunDir = filepath.Dir(spec.RepoRoot)
	main.WorktreePath = spec.RepoRoot
	assertGitViolation(t, CleanupWorktree(t.Context(), main))

	other := spec
	other.RunDir = fixtureDir(t)
	other.WorktreePath = filepath.Join(other.RunDir, "worktree")
	if err := os.Symlink(spec.WorktreePath, other.WorktreePath); err != nil {
		t.Fatal(err)
	}
	assertGitViolation(t, CleanupWorktree(t.Context(), other))

	unregistered := spec
	unregistered.RunDir = fixtureDir(t)
	unregistered.WorktreePath = filepath.Join(unregistered.RunDir, "worktree")
	fixtureGit(t, unregistered.RunDir, "init", "-q", "-b", "main", unregistered.WorktreePath)
	assertGitViolation(t, CleanupWorktree(t.Context(), unregistered))
	if err := VerifyExclusiveState(t.Context(), spec, base, true); err != nil {
		t.Fatal(err)
	}
	writeFile(t, spec.WorktreePath, "tracked.txt", "delivery\n")
	cp := checkpoint(t, spec, base)
	if err := CleanupWorktree(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, spec.RunDir, "worktree")
	if got := fixtureGit(t, spec.RepoRoot, "rev-parse", "refs/heads/"+spec.Branch); got != cp.CommitSHA {
		t.Fatalf("delivery branch points to %s, want %s", got, cp.CommitSHA)
	}
	diff, err := DiffBetween(t.Context(), spec, base, cp.CommitSHA)
	if err != nil || diff.DiffStat.FilesChanged != 1 || !strings.Contains(diff.Patch, "+delivery\n") {
		t.Fatalf("diff after cleanup = %+v, %v", diff, err)
	}
	assertFile(t, spec.RepoRoot, "tracked.txt", "base\n")
}

func TestCheckpointRefsSurviveRollbackCleanupBranchDeleteAndGC(t *testing.T) {
	spec, base := fixtureWorktree(t)

	writeFile(t, spec.WorktreePath, "tracked.txt", "checkpoint one\n")
	cp1 := checkpoint(t, spec, base)
	ref1, err := CreateCheckpointRef(t.Context(), spec, "cp-001", cp1.CommitSHA)
	if err != nil || ref1 != "refs/csm/"+spec.RunID+"/checkpoints/cp-001" {
		t.Fatalf("CreateCheckpointRef(cp-001) = %q, %v", ref1, err)
	}
	// Empty-diff checkpoint still gets its own create-only ref pinning cp1.CommitSHA.
	cp2 := checkpoint(t, spec, cp1.CommitSHA)
	if !cp2.EmptyDiff || cp2.CommitSHA != cp1.CommitSHA {
		t.Fatalf("expected empty-diff cp-002, got %+v", cp2)
	}
	ref2, err := CreateCheckpointRef(t.Context(), spec, "cp-002", cp2.CommitSHA)
	if err != nil || ref2 != "refs/csm/"+spec.RunID+"/checkpoints/cp-002" {
		t.Fatalf("CreateCheckpointRef(cp-002) = %q, %v", ref2, err)
	}
	// Create-only: never silently overwrite an existing ref (same or different SHA).
	for _, targetSHA := range []string{cp1.CommitSHA, base} {
		if _, err := CreateCheckpointRef(t.Context(), spec, "cp-001", targetSHA); err == nil {
			t.Fatalf("CreateCheckpointRef overwrote existing ref with %s", targetSHA)
		} else {
			assertGitViolation(t, err)
		}
	}
	// Private refs do not pollute git branch or git tag listings.
	if branches := fixtureGit(t, spec.RepoRoot, "branch", "-a"); strings.Contains(branches, "checkpoints") {
		t.Fatalf("private checkpoint refs leaked into git branch: %s", branches)
	}
	if tags := fixtureGit(t, spec.RepoRoot, "tag", "-l"); tags != "" {
		t.Fatalf("private checkpoint refs leaked into git tag: %s", tags)
	}

	// Roll back to base and create cp-003 on a new lineage.
	if err := Rollback(t.Context(), spec, base, cp2.CommitSHA); err != nil {
		t.Fatal(err)
	}
	writeFile(t, spec.WorktreePath, "tracked.txt", "checkpoint three\n")
	cp3 := checkpoint(t, spec, base)
	ref3, err := CreateCheckpointRef(t.Context(), spec, "cp-003", cp3.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	expected := []CheckpointRef{
		{ID: "cp-001", Ref: ref1, CommitSHA: cp1.CommitSHA},
		{ID: "cp-002", Ref: ref2, CommitSHA: cp2.CommitSHA},
		{ID: "cp-003", Ref: ref3, CommitSHA: cp3.CommitSHA},
	}
	if err := VerifyCheckpointRefs(t.Context(), spec, expected); err != nil {
		t.Fatalf("VerifyCheckpointRefs after rollback: %v", err)
	}

	// Clean up worktree, explicitly delete delivery branch, expire reflogs, and GC.
	if err := CleanupWorktree(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, spec.RepoRoot, "branch", "-D", spec.Branch)
	fixtureGit(t, spec.RepoRoot, "reflog", "expire", "--expire-unreachable=now", "--all")
	fixtureGit(t, spec.RepoRoot, "gc", "--prune=now", "--quiet")

	if err := VerifyCheckpointRefs(t.Context(), spec, expected); err != nil {
		t.Fatalf("VerifyCheckpointRefs after cleanup + branch delete + GC: %v", err)
	}
	for _, tc := range []struct {
		name, from, to, wantPatch string
	}{
		{"rolled_back_cp1", base, cp1.CommitSHA, "+checkpoint one\n"},
		{"empty_diff_cp2", base, cp2.CommitSHA, "+checkpoint one\n"},
		{"final_cp3", base, cp3.CommitSHA, "+checkpoint three\n"},
		{"cross_lineage", cp1.CommitSHA, cp3.CommitSHA, "+checkpoint three\n"},
	} {
		diff, err := DiffBetween(t.Context(), spec, tc.from, tc.to)
		if err != nil || !strings.Contains(diff.Patch, tc.wantPatch) {
			t.Fatalf("DiffBetween(%s) after GC = %+v, %v", tc.name, diff, err)
		}
	}
	// Reusing the same run ID fails closed while historical checkpoint refs exist.
	if _, err := CreateWorktree(t.Context(), spec.RepoRoot, fixtureDir(t), spec.RunID, base); err == nil {
		t.Fatal("CreateWorktree accepted a run ID that already has private checkpoint refs")
	}
}

func TestCheckpointRefIntegrityAndBuilderTampering(t *testing.T) {
	spec, base := fixtureWorktree(t)
	writeFile(t, spec.WorktreePath, "tracked.txt", "first\n")
	cp1 := checkpoint(t, spec, base)
	ref1, err := CreateCheckpointRef(t.Context(), spec, "cp-001", cp1.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	expected := []CheckpointRef{{ID: "cp-001", Ref: ref1, CommitSHA: cp1.CommitSHA}}

	// Builder deleting or adding a private checkpoint ref is caught by VerifyUnchanged.
	before, err := CaptureGitState(t.Context(), spec, cp1.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, spec.RepoRoot, "update-ref", "refs/csm/"+spec.RunID+"/checkpoints/cp-002", cp1.CommitSHA)
	assertGitViolation(t, before.VerifyUnchanged(t.Context(), spec, cp1.CommitSHA))
	// Orphan ref not present in checkpoints.json also fails VerifyCheckpointRefs.
	assertGitViolation(t, VerifyCheckpointRefs(t.Context(), spec, expected))
	fixtureGit(t, spec.RepoRoot, "update-ref", "-d", "refs/csm/"+spec.RunID+"/checkpoints/cp-002")

	// Repointed ref fails closed.
	fixtureGit(t, spec.RepoRoot, "update-ref", ref1, base)
	assertGitViolation(t, VerifyCheckpointRefs(t.Context(), spec, expected))

	// Deleted ref fails closed for pinned checkpoints, while legacy empty-Ref entry succeeds.
	fixtureGit(t, spec.RepoRoot, "update-ref", "-d", ref1)
	assertGitViolation(t, VerifyCheckpointRefs(t.Context(), spec, expected))
	legacy := []CheckpointRef{{ID: "cp-001", Ref: "", CommitSHA: cp1.CommitSHA}}
	if err := VerifyCheckpointRefs(t.Context(), spec, legacy); err != nil {
		t.Fatalf("legacy checkpoint without ref was rejected: %v", err)
	}

	// If an unpinned legacy commit is rolled back and pruned by Git GC, DiffBetween fails closed clearly.
	if err := Rollback(t.Context(), spec, base, cp1.CommitSHA); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, spec.RepoRoot, "reflog", "expire", "--expire-unreachable=now", "--all")
	fixtureGit(t, spec.RepoRoot, "gc", "--prune=now", "--quiet")
	if _, err := DiffBetween(t.Context(), spec, base, cp1.CommitSHA); err == nil || !strings.Contains(err.Error(), "pruned by Git GC") {
		t.Fatalf("expected clear GC-pruned error for legacy unpinned commit, got %v", err)
	}
}

func fixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func fixtureRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := fixtureDir(t)
	fixtureGit(t, repo, "init", "-q", "-b", "main")
	writeFile(t, repo, "tracked.txt", "base\n")
	writeFile(t, repo, "original.txt", "rename this\n")
	writeFile(t, repo, ".gitignore", "*.ignored\n")
	fixtureGit(t, repo, "add", "-A")
	fixtureGit(t, repo, "commit", "-q", "-m", "base")
	return repo, fixtureGit(t, repo, "rev-parse", "HEAD")
}

func fixtureWorktree(t *testing.T) (WorktreeSpec, string) {
	t.Helper()
	repo, base := fixtureRepo(t)
	spec, err := CreateWorktree(t.Context(), repo, fixtureDir(t), "test-run", base)
	if err != nil {
		t.Fatal(err)
	}
	return spec, base
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitLine(t.Context(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func checkpoint(t *testing.T, spec WorktreeSpec, head string) CommitResult {
	t.Helper()
	result, err := CommitCheckpoint(t.Context(), spec, head, "CSM code checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, dir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(data) != want {
		t.Fatalf("%s = %q, %v, want %q", name, data, err, want)
	}
}

func assertAbsent(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists or cannot be inspected: %v", name, err)
	}
}

func assertGitViolation(t *testing.T, err error) {
	t.Helper()
	var violation *GitStateViolationError
	if !errors.As(err, &violation) || violation.ErrorCode() != "git_state_violation" {
		t.Fatalf("expected git_state_violation, got %v", err)
	}
}

func TestCaptureDirtyPatchPreservesIndexAndCapsBytes(t *testing.T) {
	spec, head := fixtureWorktree(t)
	ctx := t.Context()
	clean, err := CaptureDirtyPatch(ctx, spec, head, 0)
	if err != nil || clean.Dirty || clean.PatchStatus != "empty" || len(clean.Patch) != 0 || len(clean.PatchSHA256) != 64 {
		t.Fatalf("clean patch = %+v, %v", clean, err)
	}
	writeFile(t, spec.WorktreePath, "tracked.txt", "updated\n")
	fixtureGit(t, spec.WorktreePath, "add", "tracked.txt")
	writeFile(t, spec.WorktreePath, "untracked.txt", "preserved work\n")
	if err := os.Remove(filepath.Join(spec.WorktreePath, "original.txt")); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(spec.WorktreeGitDir, "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	full, err := CaptureDirtyPatch(ctx, spec, head, 0)
	if err != nil || !full.Dirty || full.PatchStatus != "complete" || full.DiffStat.FilesChanged != 3 ||
		!reflect.DeepEqual(full.Modified, []string{"tracked.txt"}) || !reflect.DeepEqual(full.Untracked, []string{"untracked.txt"}) ||
		!reflect.DeepEqual(full.Deleted, []string{"original.txt"}) || !reflect.DeepEqual(full.Added, []string{"untracked.txt"}) ||
		!strings.Contains(string(full.Patch), "+preserved work") {
		t.Fatalf("dirty patch = %+v, %v", full, err)
	}
	truncated, err := CaptureDirtyPatch(ctx, spec, head, 17)
	if err != nil || truncated.PatchStatus != "truncated" || string(truncated.Patch) != string(full.Patch[:17]) ||
		truncated.PatchSHA256 == full.PatchSHA256 {
		t.Fatalf("truncated patch = %+v, %v", truncated, err)
	}
	after, err := os.ReadFile(index)
	if err != nil || string(after) != string(before) {
		t.Fatalf("capture changed the worktree index: %v", err)
	}
	writeFile(t, spec.WorktreePath, "tracked.txt", "worktree differs from staging\n")
	if patch, err := CaptureDirtyPatch(ctx, spec, head, 0); err == nil || !patch.Dirty {
		t.Fatalf("accepted incomplete staged evidence: %+v, %v", patch, err)
	}
	_, err = CaptureDirtyPatch(ctx, spec, strings.Repeat("a", len(head)), 0)
	assertGitViolation(t, err)
}

func TestCleanupWorktreeWithOptionsChecksHeadAndRefs(t *testing.T) {
	spec, base := fixtureWorktree(t)
	writeFile(t, spec.WorktreePath, "tracked.txt", "checkpoint\n")
	cp := checkpoint(t, spec, base)
	ref, err := CreateCheckpointRef(t.Context(), spec, "cp-001", cp.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	expected := CheckpointRef{ID: "cp-001", Ref: ref, CommitSHA: cp.CommitSHA}
	writeFile(t, spec.WorktreePath, "dirty.txt", "untracked\n")
	assertGitViolation(t, CleanupWorktreeWithOptions(t.Context(), spec, cp.CommitSHA, false, expected))
	assertGitViolation(t, CleanupWorktreeWithOptions(t.Context(), spec, base, true, expected))
	assertGitViolation(t, CleanupWorktreeWithOptions(t.Context(), spec, cp.CommitSHA, true))
	wrong := spec
	wrong.Branch = "main"
	assertGitViolation(t, CleanupWorktreeWithOptions(t.Context(), wrong, cp.CommitSHA, true, expected))
	wrong = spec
	wrong.WorktreePath = spec.RepoRoot
	assertGitViolation(t, CleanupWorktreeWithOptions(t.Context(), wrong, cp.CommitSHA, true, expected))
	if err := CleanupWorktreeWithOptions(t.Context(), spec, cp.CommitSHA, true, expected); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, spec.RunDir, "worktree")
	for _, name := range []string{ref, "refs/heads/" + spec.Branch} {
		if actual := fixtureGit(t, spec.RepoRoot, "rev-parse", name); actual != cp.CommitSHA {
			t.Fatalf("cleanup moved %s to %s", name, actual)
		}
	}
}

func TestReplayDeltaWithMessageArtifactEntriesAndAncestry(t *testing.T) {
	ctx := t.Context()
	repo, base := fixtureRepo(t)
	upstream, err := CreateWorktree(ctx, repo, fixtureDir(t), "u1", base)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, upstream.WorktreePath, "db.py", "v1\n")
	u1, err := CommitCheckpoint(ctx, upstream, base, "db v1")
	if err != nil {
		t.Fatal(err)
	}
	backend, err := CreateWorktree(ctx, repo, fixtureDir(t), "b1", u1.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, backend.WorktreePath, "server.py", "server\n")
	b1, err := CommitCheckpoint(ctx, backend, u1.CommitSHA, "backend v1")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, upstream.WorktreePath, "db.py", "v2\n")
	u2, err := CommitCheckpoint(ctx, upstream, u1.CommitSHA, "db v2")
	if err != nil {
		t.Fatal(err)
	}

	// Candidate replay uses custom commit message (not "accepted") and preserves mode+content.
	candTree, err := CreateWorktree(ctx, repo, fixtureDir(t), "c1", u2.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	candHead, err := ReplayDeltaWithMessage(ctx, candTree, u2.CommitSHA, u1.CommitSHA, b1.CommitSHA, "CSM retain candidate delta pending revalidation: backend")
	if err != nil {
		t.Fatal(err)
	}
	msg := fixtureGit(t, candTree.WorktreePath, "log", "-1", "--pretty=%s", candHead)
	if strings.Contains(strings.ToLower(msg), "accepted") || !strings.Contains(msg, "pending revalidation") {
		t.Fatalf("unexpected candidate commit message: %q", msg)
	}
	e1, err := ArtifactEntries(ctx, backend, b1.CommitSHA, []string{"server.py"})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := ArtifactEntries(ctx, candTree, candHead, []string{"server.py"})
	if err != nil {
		t.Fatal(err)
	}
	if e1["server.py"] != e2["server.py"] {
		t.Fatalf("artifact entries differ: %q vs %q", e1["server.py"], e2["server.py"])
	}

	// File mode drift is detected by ArtifactEntries even when blob content is identical.
	if err := os.Chmod(filepath.Join(candTree.WorktreePath, "server.py"), 0755); err != nil {
		t.Fatal(err)
	}
	modeChanged, err := CommitCheckpoint(ctx, candTree, candHead, "chmod")
	if err != nil {
		t.Fatal(err)
	}
	v1, _ := ArtifactVersions(ctx, backend, b1.CommitSHA, []string{"server.py"})
	vMode, _ := ArtifactVersions(ctx, candTree, modeChanged.CommitSHA, []string{"server.py"})
	eMode, err := ArtifactEntries(ctx, candTree, modeChanged.CommitSHA, []string{"server.py"})
	if err != nil {
		t.Fatal(err)
	}
	if v1["server.py"] != vMode["server.py"] || e1["server.py"] == eMode["server.py"] {
		t.Fatalf("expected ArtifactEntries to detect mode drift while blob matches: e1=%q eMode=%q", e1["server.py"], eMode["server.py"])
	}

	// Ancestry check distinguishes real ancestor vs unrelated commit.
	if ok, err := IsAncestor(ctx, candTree, u2.CommitSHA, candHead); err != nil || !ok {
		t.Fatalf("expected u2 ancestor of candHead: ok=%v err=%v", ok, err)
	}
	if ok, err := IsAncestor(ctx, candTree, b1.CommitSHA, candHead); err != nil || ok {
		t.Fatalf("expected b1 NOT ancestor of candHead: ok=%v err=%v", ok, err)
	}

	// Replay conflict returns ErrMergeConflict and keeps target worktree clean at base.
	conflictBase, err := CreateWorktree(ctx, repo, fixtureDir(t), "u3", u2.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, conflictBase.WorktreePath, "server.py", "conflicting\n")
	u3, err := CommitCheckpoint(ctx, conflictBase, u2.CommitSHA, "conflict")
	if err != nil {
		t.Fatal(err)
	}
	conflictCand, err := CreateWorktree(ctx, repo, fixtureDir(t), "c2", u3.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplayDeltaWithMessage(ctx, conflictCand, u3.CommitSHA, u1.CommitSHA, b1.CommitSHA, "candidate"); !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("expected ErrMergeConflict, got %v", err)
	}
	if err := VerifyExclusiveState(ctx, conflictCand, u3.CommitSHA, true); err != nil {
		t.Fatalf("conflict left dirty worktree: %v", err)
	}
}

func TestRecoveryAfterInterruptedCheckpoint(t *testing.T) {
	for _, stage := range []string{"prepared", "pinned", "installed", "edited", "unexpected-reflog"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			spec, base := fixtureWorktree(t)
			guard, err := CaptureAttemptState(ctx, spec, base)
			if err != nil {
				t.Fatal(err)
			}
			path := spec.WorktreePath
			writeFile(t, path, "tracked.txt", "in flight\n")
			writeFile(t, path, "additional.txt", "preserve me\n")
			scene, paths, err := InspectEdits(ctx, spec, base)
			if err != nil || len(paths) != 2 {
				t.Fatalf("inspect: %v %v", paths, err)
			}
			p, err := PrepareRecovery(ctx, spec, base, "cp-001", scene)
			if err != nil {
				t.Fatal(err)
			}
			apply := func() error { return ApplyRecovery(ctx, spec, base, guard.Evidence(), nil, *p) }
			switch stage {
			case "pinned":
				_, err = CreateCheckpointRef(ctx, spec, p.Pin.ID, p.Pin.CommitSHA)
			case "installed", "edited", "unexpected-reflog":
				err = InstallCheckpoint(ctx, spec, base, nil, *p)
			}
			if err != nil {
				t.Fatal(err)
			}
			switch stage {
			case "edited":
				writeFile(t, path, "tracked.txt", "later user edit\n")
				if err := apply(); err == nil {
					t.Fatal("discarded a change made after the checkpoint")
				}
				assertFile(t, path, "tracked.txt", "later user edit\n")
				return
			case "unexpected-reflog":
				fixtureGit(t, path, "reset", "--mixed", "HEAD")
				if err := apply(); err == nil {
					t.Fatal("accepted an unrecorded reset")
				}
				assertFile(t, path, "tracked.txt", "in flight\n")
				return
			}
			// A second crash can occur after the reset but before the Run is saved.
			for attempt := 1; attempt <= 2; attempt++ {
				if err := apply(); err != nil {
					t.Fatalf("apply %d: %v", attempt, err)
				}
				if err := VerifyExclusiveState(ctx, spec, base, true); err != nil {
					t.Fatal(err)
				}
				assertFile(t, path, "tracked.txt", "base\n")
				assertAbsent(t, path, "additional.txt")
				if got := fixtureGit(t, path, "show", p.Pin.Ref+":additional.txt"); got != "preserve me" {
					t.Fatalf("lost checkpoint content: %q", got)
				}
			}
		})
	}
}

func TestSavedInspectionChecksGitMetadataWithoutInvokingGit(t *testing.T) {
	ctx := t.Context()
	spec, base := fixtureWorktree(t)
	ref, err := CreateCheckpointRef(ctx, spec, "cp-001", base)
	if err != nil {
		t.Fatal(err)
	}
	expected := []CheckpointRef{{ID: "cp-001", Ref: ref, CommitSHA: base}}
	digest, err := InspectionDigest(ctx, spec.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	table, err := InspectionReftableDigest(ctx, spec.WorktreeGitDir)
	if err != nil {
		t.Fatal(err)
	}
	check := func() error { return VerifySavedInspection(ctx, spec, base, digest, table, false, expected) }
	if err := check(); err != nil {
		t.Fatalf("initial inspection: %v", err)
	}
	if table == "" {
		fixtureGit(t, spec.RepoRoot, "pack-refs", "--all")
	}
	t.Setenv("PATH", t.TempDir())
	if err := check(); err != nil {
		t.Fatalf("inspection after packing refs: %v", err)
	}
	writeFile(t, spec.WorktreePath, "tracked.txt", "unsaved\n")
	assertGitViolation(t, check())
	writeFile(t, spec.WorktreePath, "tracked.txt", "base\n")
	if err := check(); err != nil {
		t.Fatal(err)
	}
	// Metadata must be read from the expected file, even when the redirected
	// file has byte-for-byte identical contents.
	head := filepath.Join(spec.WorktreeGitDir, "HEAD")
	if err := os.Rename(head, head+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(head+".saved", head); err != nil {
		t.Fatal(err)
	}
	assertGitViolation(t, check())
}
