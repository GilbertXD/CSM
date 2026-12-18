package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// InspectEdits does not stage files, create objects, or change refs. Include
// untracked content and index state in the host's compare-and-swap token.
func InspectEdits(ctx context.Context, spec WorktreeSpec, base string) (digest string, paths []string, err error) {
	if err = VerifyExclusiveState(ctx, spec, base, false); err != nil {
		return
	}
	path := spec.WorktreePath
	state, err := git(ctx, path, "status", "--porcelain=v1", "--no-renames", "-z", "--ignored=matching", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return
	}
	for line := range bytes.SplitSeq(state, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		if len(line) <= 3 || line[0] != ' ' && line[0] != '?' || line[1] == 'U' || bytes.HasSuffix(line, []byte("/")) {
			return "", nil, errors.New("ignored, staged, nested or conflicted content requires manual inspection")
		}
		paths = append(paths, string(line[3:]))
	}
	content, err := InspectionDigest(ctx, path)
	if err != nil {
		return
	}
	return fmt.Sprintf("%x", sha256.Sum256(append(state, content...))), paths, nil
}

// A Continue authorization permits initial edits only. Git identity and
// checkpoint integrity must still be unchanged when the executor returns.
func CaptureContinuedState(ctx context.Context, spec WorktreeSpec, base string) (GitStateSnapshot, error) {
	return captureGitState(ctx, spec, base, false)
}

// PrepareRecovery creates an unreferenced object via a disposable index. No
// branch or worktree can move until its exact SHA is in a durable decision.
func PrepareRecovery(ctx context.Context, spec WorktreeSpec, base, digest string) (string, error) {
	got, paths, err := InspectEdits(ctx, spec, base)
	if err != nil || got != digest || len(paths) == 0 {
		return "", errors.New("changed or empty recovery scene")
	}
	dirty, err := CaptureDirtyPatch(ctx, spec, base, MaxDirtyPatchBytes)
	if err != nil {
		return "", err
	}
	if dirty.PatchStatus != "complete" || !commitPattern.MatchString(dirty.TreeSHA) {
		return "", errors.New("incomplete recovery snapshot")
	}
	// Refuse lossy filters, symlinks, nested repositories and special files.
	for _, name := range paths {
		file, err := os.Lstat(filepath.Join(spec.WorktreePath, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !file.Mode().IsRegular() {
			return "", errors.New("cannot preserve non-regular file")
		}
		raw, err := gitLine(ctx, spec.WorktreePath, "hash-object", "--no-filters", "--", name)
		if err != nil {
			return "", err
		}
		stored, err := gitLine(ctx, spec.WorktreePath, "rev-parse", "--verify", dirty.TreeSHA+":"+name)
		if err != nil || stored != raw {
			return "", errors.New("Git cannot preserve exact file content")
		}
	}
	return gitLine(ctx, spec.WorktreePath, "commit-tree", dirty.TreeSHA, "-p", base, "-m", "CSM preserved recovery scene")
}

// ApplyRecovery accepts only three observable states: the approved edits,
// their clean pinned snapshot, or the already-restored base. --mixed changes
// only the index and branch. --keep refuses conflicting edits; never git clean.
func ApplyRecovery(ctx context.Context, spec WorktreeSpec, base, digest string, refs []CheckpointRef, pin CheckpointRef, rollback bool) error {
	parent, err := gitLine(ctx, spec.RepoRoot, "show", "-s", "--format=%P", pin.CommitSHA, "--")
	if err != nil || parent != base {
		return errors.New("invalid recovery parent")
	}
	all := append(append([]CheckpointRef{}, refs...), pin)
	pinned := VerifyCheckpointRefs(ctx, spec, all) == nil
	if !pinned {
		if err := VerifyCheckpointRefs(ctx, spec, refs); err != nil {
			return err
		}
	}
	if VerifyExclusiveState(ctx, spec, pin.CommitSHA, true) != nil {
		if pinned && rollback && VerifyExclusiveState(ctx, spec, base, true) == nil {
			return nil
		}
		seen, _, err := InspectEdits(ctx, spec, base)
		if err != nil || seen != digest {
			return errors.New("recovery scene changed before publication")
		}
		if !pinned {
			if _, err = CreateCheckpointRef(ctx, spec, pin.ID, pin.CommitSHA); err != nil {
				return err
			}
		}
		if _, err = git(ctx, spec.WorktreePath, "reset", "--mixed", "--no-recurse-submodules", pin.CommitSHA, "--"); err != nil {
			return err
		}
	}
	if err := VerifyCheckpointRefs(ctx, spec, all); err != nil {
		return err
	}
	if err := VerifyExclusiveState(ctx, spec, pin.CommitSHA, true); err != nil {
		return err
	}
	if rollback {
		if _, err := git(ctx, spec.WorktreePath, "reset", "--keep", "--no-recurse-submodules", base); err != nil {
			return err
		}
		return VerifyExclusiveState(ctx, spec, base, true)
	}
	return nil
}

func DirectDigest(ctx context.Context, dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !filepath.IsAbs(dir) {
		return "", errors.New("missing or replaced workspace")
	}
	return contentDigest(ctx, dir, false)
}

// Evidence preserves the launch-time Git guard across process death, even
// when a checkout was moved away from its original HEAD and then moved back.
func (s GitStateSnapshot) Evidence() string {
	if s.gitFile == nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%x%x%x%x", s.gitFileDigest, s.headLog, s.branchLog, s.checkpointRefs))))
}
