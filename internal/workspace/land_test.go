package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func landingFixture(t *testing.T) Landing {
	t.Helper()
	spec, base := fixtureWorktree(t)
	writeFile(t, spec.WorktreePath, "tracked.txt", "new\n")
	writeFile(t, spec.WorktreePath, "added.txt", "delivery\n")
	tip := checkpoint(t, spec, base)
	return Landing{Spec: spec, Branch: "main", Base: base, Commit: tip.CommitSHA}
}

func TestLandRefusesUnsafeTargets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, l *Landing)
	}{
		{"detached", func(t *testing.T, l *Landing) {
			fixtureGit(t, l.Spec.RepoRoot, "checkout", "--detach", "-q")
		}},
		{"wrong checkout", func(t *testing.T, l *Landing) {
			fixtureGit(t, l.Spec.RepoRoot, "branch", "other", l.Base)
			l.Branch = "other"
		}},
		{"moved target", func(t *testing.T, l *Landing) {
			fixtureGit(t, l.Spec.RepoRoot, "commit", "--allow-empty", "-qm", "moved")
		}},
		{"divergent delivery", func(t *testing.T, l *Landing) {
			fixtureGit(t, l.Spec.RepoRoot, "commit", "--allow-empty", "-qm", "different base")
			l.Base = fixtureGit(t, l.Spec.RepoRoot, "rev-parse", "HEAD")
		}},
		{"in progress", func(t *testing.T, l *Landing) {
			writeFile(t, l.Spec.RepoRoot, ".git/MERGE_HEAD", l.Commit+"\n")
		}},
		{"dirty", func(t *testing.T, l *Landing) {
			writeFile(t, l.Spec.RepoRoot, "tracked.txt", "draft")
		}},
		{"hidden edit", func(t *testing.T, l *Landing) {
			fixtureGit(t, l.Spec.RepoRoot, "update-index", "--assume-unchanged", "tracked.txt")
			writeFile(t, l.Spec.RepoRoot, "tracked.txt", "draft")
		}},
		{"untracked", func(t *testing.T, l *Landing) {
			writeFile(t, l.Spec.RepoRoot, "notes", "draft")
		}},
		{"replacement", func(t *testing.T, l *Landing) {
			fixtureGit(t, l.Spec.RepoRoot, "replace", l.Commit, l.Base)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := landingFixture(t)
			tc.prepare(t, &l)
			root := l.Spec.RepoRoot
			before := fixtureGit(t, root, "rev-parse", "HEAD")
			if _, err := l.Check(t.Context()); err == nil {
				t.Fatal("unsafe preview")
			}
			if err := l.Apply(t.Context()); err == nil {
				t.Fatal("unsafe landing")
			}
			if got := fixtureGit(t, root, "rev-parse", "HEAD"); got != before {
				t.Fatalf("target changed from %s to %s", before, got)
			}
			if _, err := os.Lstat(filepath.Join(root, "added.txt")); !os.IsNotExist(err) {
				t.Fatalf("checkout changed: %v", err)
			}
		})
	}
}

func TestLandPreservesIgnoredFilesAndChecksAgainUnderLocks(t *testing.T) {
	l := landingFixture(t)
	root := l.Spec.RepoRoot
	writeFile(t, root, ".git/info/exclude", "added.txt\n")
	writeFile(t, root, ".git/hooks/reference-transaction", "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(root, ".git/hooks/reference-transaction"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "added.txt", "private")
	if err := l.Apply(t.Context()); err == nil {
		t.Fatal("overwrote ignored file")
	}
	path := filepath.Join(root, "added.txt")
	if data, err := os.ReadFile(path); err != nil || string(data) != "private" {
		t.Fatalf("lost file: %q %v", data, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "other.ignored", "keep")
	if err := l.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "other.ignored")); err != nil || string(data) != "keep" {
		t.Fatalf("lost unrelated file: %q %v", data, err)
	}
	if head, err := l.Check(t.Context()); err != nil || head != l.Commit {
		t.Fatalf("result: %s, %v", head, err)
	}
}

func TestLandPreservesNestedRepository(t *testing.T) {
	spec, base := fixtureWorktree(t)
	fixtureGit(t, spec.WorktreePath, "update-index", "--add", "--cacheinfo", "160000,"+base+",nested")
	fixtureGit(t, spec.WorktreePath, "commit", "-qm", "add nested repository")
	l := Landing{Spec: spec, Branch: "main", Base: base, Commit: fixtureGit(t, spec.WorktreePath, "rev-parse", "HEAD")}
	if _, err := l.Check(t.Context()); err == nil {
		t.Fatal("gitlink needs manual integration")
	}
	nested := filepath.Join(spec.WorktreePath, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, nested, "private.ignored", "keep")
	if err := CheckAutomaticCleanup(t.Context(), spec); err == nil {
		t.Fatal("cleanup would delete nested content")
	}
}
