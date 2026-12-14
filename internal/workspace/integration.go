package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrMergeConflict = errors.New("integration conflict")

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
		return base, fmt.Errorf("%w applying retained task delta: %v", ErrMergeConflict, err)
	}
	result, err := CommitCheckpoint(ctx, spec, base, "CSM reuse accepted task delta")
	return result.CommitSHA, err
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
