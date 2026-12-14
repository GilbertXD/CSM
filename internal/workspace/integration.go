package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var ErrMergeConflict = errors.New("integration conflict")

// IsolatePythonCache keeps incidental bytecode out of a plan checkpoint even
// when the branch that owns .gitignore has not been joined yet. Preserve the
// bytes outside the checkout. Tracked files and named outputs stay visible.
func IsolatePythonCache(ctx context.Context, spec WorktreeSpec, outputs []string) (int, error) {
	raw, err := git(ctx, spec.WorktreePath, "ls-files", "--others", "--exclude-standard", "-z", "--", ":(glob)**/__pycache__/*.pyc")
	if err != nil || len(raw) == 0 {
		return 0, err
	}
	root, err := os.OpenRoot(spec.RunDir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var archive string
	count := 0
	for _, path := range strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		if slices.Contains(outputs, path) {
			continue
		}
		src := filepath.Join("worktree", path)
		info, err := root.Lstat(src)
		if err != nil {
			return count, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if archive == "" {
			dir, err := os.MkdirTemp(spec.RunDir, "python-cache-")
			if err != nil {
				return count, err
			}
			archive = filepath.Base(dir)
		}
		dst := filepath.Join(archive, path)
		if err := root.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return count, err
		}
		if err := root.Rename(src, dst); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// MergeCommits operates only in a fresh managed checkout. In a conflict the
// original branches survive and no conflicted index is used for verification.
func MergeCommits(ctx context.Context, spec WorktreeSpec, head string, commits []string) (string, error) {
	for _, sha := range commits {
		if err := VerifyExclusiveState(ctx, spec, head, true); err != nil {
			return head, err
		}
		if err := requireCommit(ctx, spec.WorktreePath, sha); err != nil {
			return head, err
		}
		if _, err := git(ctx, spec.WorktreePath, "merge", "--no-edit", "--no-gpg-sign", "--no-verify", "-m", "CSM integration", sha); err != nil {
			files, listErr := git(ctx, spec.WorktreePath, "diff", "--name-only", "--diff-filter=U")
			if listErr == nil && len(files) > 0 {
				if _, abortErr := git(ctx, spec.WorktreePath, "merge", "--abort"); abortErr != nil {
					return head, abortErr
				}
				if checkErr := VerifyExclusiveState(ctx, spec, head, true); checkErr != nil {
					return head, checkErr
				}
				return head, fmt.Errorf("%w: %s", ErrMergeConflict, strings.TrimSpace(string(files)))
			}
			return head, err
		}
		var err error
		head, err = gitLine(ctx, spec.WorktreePath, "rev-parse", "HEAD")
		if err != nil {
			return head, err
		}
	}
	return head, VerifyExclusiveState(ctx, spec, head, true)
}

// ArtifactVersions uses Git blob/tree identities. A tree already binds file
// names, modes and nested content. Literal paths never become Git pathspecs.
func ArtifactVersions(ctx context.Context, spec WorktreeSpec, head string, paths []string) (map[string]string, error) {
	versions := map[string]string{}
	for _, path := range paths {
		obj, err := gitLine(ctx, spec.WorktreePath, "rev-parse", "--verify", head+":"+strings.TrimSuffix(path, "/"))
		if err != nil || !commitPattern.MatchString(obj) {
			return nil, fmt.Errorf("missing artifact %q at %s", path, head)
		}
		if strings.HasSuffix(path, "/") {
			kind, err := gitLine(ctx, spec.WorktreePath, "cat-file", "-t", obj)
			if err != nil || kind != "tree" {
				return nil, fmt.Errorf("expected directory %q", path)
			}
		}
		versions[path] = obj
	}
	return versions, nil
}

// ReplayDelta carries only the previously accepted task delta to a new
// upstream commit. The old checkout, history and session are never reused.
func ReplayDelta(ctx context.Context, spec WorktreeSpec, base, oldBase, oldHead string) (string, error) {
	return ReplayDeltaWithMessage(ctx, spec, base, oldBase, oldHead, "CSM reuse accepted task delta")
}

// ReplayDeltaWithMessage replays the task delta from oldBase..oldHead onto base
// with an explicit commit message so retained candidates are never mislabeled
// as already-accepted outputs.
func ReplayDeltaWithMessage(ctx context.Context, spec WorktreeSpec, base, oldBase, oldHead, message string) (string, error) {
	if err := VerifyExclusiveState(ctx, spec, base, true); err != nil {
		return base, err
	}
	patch, err := gitDiff(ctx, spec, oldBase, oldHead, "--binary", "--full-index", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/")
	if err != nil || len(patch) == 0 {
		return base, err
	}
	cmd := gitCommand(ctx, spec.WorktreePath, "apply", "--index", "--whitespace=nowarn", "-")
	cmd.Stdin = bytes.NewReader(patch)
	if _, err = runGit(cmd, "apply"); err != nil {
		if checkErr := VerifyExclusiveState(ctx, spec, base, true); checkErr != nil {
			return base, checkErr
		}
		return base, fmt.Errorf("%w applying retained task delta: %v", ErrMergeConflict, err)
	}
	result, err := CommitCheckpoint(ctx, spec, base, message)
	return result.CommitSHA, err
}

// ArtifactEntries returns the exact Git tree entry ("<mode> <type> <object>")
// for each declared path at head, binding file mode as well as content.
func ArtifactEntries(ctx context.Context, spec WorktreeSpec, head string, paths []string) (map[string]string, error) {
	entries := map[string]string{}
	for _, path := range paths {
		clean := strings.TrimSuffix(path, "/")
		raw, err := git(ctx, spec.WorktreePath, "ls-tree", "-z", head, "--", clean)
		if err != nil || len(raw) == 0 {
			return nil, fmt.Errorf("missing artifact entry %q at %s", path, head)
		}
		record := strings.TrimSuffix(string(raw), "\x00")
		meta, name, ok := strings.Cut(record, "\t")
		if !ok || name != clean {
			return nil, fmt.Errorf("unexpected artifact entry for %q at %s", path, head)
		}
		entries[path] = meta
	}
	return entries, nil
}

// IsAncestor reports whether ancestor is an ancestor of (or equal to) descendant.
func IsAncestor(ctx context.Context, spec WorktreeSpec, ancestor, descendant string) (bool, error) {
	if err := requireCommit(ctx, spec.WorktreePath, ancestor); err != nil {
		return false, err
	}
	if err := requireCommit(ctx, spec.WorktreePath, descendant); err != nil {
		return false, err
	}
	_, err := git(ctx, spec.WorktreePath, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if gitExit(err, 1) {
		return false, nil
	}
	return false, err
}

// ChangedPaths treats renames as a deletion and an addition. Both endpoints
// matter for output ownership and verification scope.
func ChangedPaths(ctx context.Context, spec WorktreeSpec, from, to string) ([]string, error) {
	raw, err := gitDiff(ctx, spec, from, to, "--no-renames", "--name-only", "-z")
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), nil
}
