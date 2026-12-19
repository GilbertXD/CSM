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

// PrepareRecovery produces a complete, unreferenced snapshot. The caller
// persists it against the attempt before creating the ref or touching HEAD.
func PrepareRecovery(ctx context.Context, spec WorktreeSpec, base, id, digest string) (*PreparedCheckpoint, error) {
	got, paths, err := InspectEdits(ctx, spec, base)
	if err != nil || got != digest || len(paths) == 0 {
		return nil, errors.New("changed or empty recovery scene")
	}
	p, err := PrepareCheckpoint(ctx, spec, base, id, "CSM preserved recovery scene")
	if err != nil {
		return nil, err
	}
	if p.Pin.CommitSHA == base {
		return nil, errors.New("incomplete recovery snapshot")
	}
	if got, _, err = InspectEdits(ctx, spec, base); err != nil || got != digest {
		return nil, errors.New("checkout changed while preserving edits")
	}
	return p, verifyFiles(ctx, spec, p.Pin.CommitSHA, paths)
}

// A clean Git status alone may hide a lossy clean filter. Check actual bytes
// before discarding any file, including on re-entry after moving HEAD.
func verifyFiles(ctx context.Context, spec WorktreeSpec, sha string, paths []string) error {
	for _, name := range paths {
		file, err := os.Lstat(filepath.Join(spec.WorktreePath, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !file.Mode().IsRegular() {
			return errors.New("cannot preserve non-regular file")
		}
		raw, err := gitLine(ctx, spec.WorktreePath, "hash-object", "--no-filters", "--", name)
		if err != nil {
			return err
		}
		stored, err := gitLine(ctx, spec.WorktreePath, "rev-parse", "--verify", sha+":"+name)
		if err != nil || stored != raw {
			return errors.New("cannot preserve exact file content in Git")
		}
	}
	return nil
}

// ApplyRecovery recognizes only the original checkout, the exact prepared
// object (including its pin) and the clean, already restored base. Never
// force a reset or clean untracked files. Incomplete index writes fail closed.
func ApplyRecovery(ctx context.Context, spec WorktreeSpec, base, guard string, refs []CheckpointRef, p PreparedCheckpoint) error {
	pin := p.Pin
	if !commitPattern.MatchString(pin.CommitSHA) || pin.ID != fmt.Sprintf("cp-%03d", len(refs)+1) {
		return errors.New("invalid prepared checkpoint")
	}
	ref, err := CheckpointRefName(spec.RunID, pin.ID)
	if err != nil || ref != pin.Ref {
		return errors.New("invalid recovery ref")
	}
	if pin.CommitSHA != base {
		parent, err := gitLine(ctx, spec.RepoRoot, "show", "-s", "--format=%P", pin.CommitSHA, "--")
		if err != nil || parent != base {
			return errors.New("invalid recovery parent")
		}
	}
	all := append(append([]CheckpointRef{}, refs...), pin)
	pinned := VerifyCheckpointRefs(ctx, spec, all) == nil
	if !pinned {
		if err := VerifyCheckpointRefs(ctx, spec, refs); err != nil {
			return err
		}
	}
	path := spec.WorktreePath
	head, err := gitLine(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil || head != base && (!pinned || head != pin.CommitSHA) {
		return errors.New("unknown worktree HEAD")
	}
	state, err := captureGitState(ctx, spec, head, false)
	if err != nil {
		return err
	}
	// Reconstruct the launch guard by removing only our recorded ref and
	// the exact reset entries that this operation could have appended.
	var resets []string
	if pinned && pin.CommitSHA != base {
		if head == pin.CommitSHA {
			resets = []string{head}
		} else if VerifyExclusiveState(ctx, spec, base, true) == nil {
			resets = []string{base, pin.CommitSHA}
		}
	}
	if pinned {
		if err = state.removeRecoveryChanges(ctx, spec, pin, resets); err != nil {
			return err
		}
	}
	if state.Evidence() != guard {
		return errors.New("the Git identity, history or refs changed since dispatch")
	}
	if len(resets) == 2 {
		return nil
	}
	if d, err := InspectionDigest(ctx, path); err != nil || d != p.Digest {
		return errors.New("recovery scene changed")
	}
	index, err := gitLine(ctx, path, "write-tree")
	if err != nil {
		return err
	}
	target, err := gitLine(ctx, path, "rev-parse", pin.CommitSHA+"^{tree}")
	if err != nil || index != p.Index && (!pinned || index != target) {
		return errors.New("unexpected recovery index")
	}
	paths, err := ChangedPaths(ctx, spec, base, pin.CommitSHA)
	if err != nil {
		return err
	}
	if err = verifyFiles(ctx, spec, pin.CommitSHA, paths); err != nil {
		return err
	}
	if !pinned {
		if _, err = CreateCheckpointRef(ctx, spec, pin.ID, pin.CommitSHA); err != nil {
			return err
		}
	}
	if head != pin.CommitSHA {
		if _, err = git(ctx, path, "reset", "--mixed", "--no-recurse-submodules", pin.CommitSHA, "--"); err != nil {
			return err
		}
	}
	if err = VerifyCheckpointRefs(ctx, spec, all); err != nil {
		return err
	}
	if err = VerifyExclusiveState(ctx, spec, pin.CommitSHA, true); err != nil {
		return err
	}
	if pin.CommitSHA != base {
		if _, err = git(ctx, path, "reset", "--keep", "--no-recurse-submodules", base); err != nil {
			return err
		}
	}
	return VerifyExclusiveState(ctx, spec, base, true)
}

func (s *GitStateSnapshot) removeRecoveryChanges(ctx context.Context, spec WorktreeSpec, pin CheckpointRef, resets []string) error {
	refs, err := git(ctx, spec.RepoRoot, "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/csm/"+spec.RunID+"/")
	if err != nil {
		return err
	}
	s.checkpointRefs = sha256.Sum256(bytes.Replace(refs, []byte(pin.Ref+"\x00"+pin.CommitSHA+"\n"), nil, 1))
	for name, sum := range map[string]*[sha256.Size]byte{"HEAD": &s.headLog, "refs/heads/" + spec.Branch: &s.branchLog} {
		log, err := git(ctx, spec.WorktreePath, "reflog", "show", "--format=%H%x00%gs", name)
		if err != nil {
			return err
		}
		for _, sha := range resets {
			prefix := []byte(sha + "\x00reset: moving to " + sha + "\n")
			if !bytes.HasPrefix(log, prefix) {
				return errors.New("unexpected worktree reflog during recovery")
			}
			log = log[len(prefix):]
		}
		*sum = sha256.Sum256(log)
	}
	return nil
}

// Evidence preserves the launch-time Git guard across process death, even
// when a checkout was moved away from its original HEAD and then moved back.
func (s GitStateSnapshot) Evidence() string {
	if s.gitFile == nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%x%x%x%x", s.gitFileDigest, s.headLog, s.branchLog, s.checkpointRefs))))
}

// PreparedCheckpoint binds an immutable object and checkout to one intent.
// Preparation never stages into the real index or moves a branch.
type PreparedCheckpoint struct {
	Pin    CheckpointRef `json:"pin"`
	Digest string        `json:"checkout_sha256"`
	Index  string        `json:"index_tree"`
}

func PrepareCheckpoint(ctx context.Context, spec WorktreeSpec, base, id, message string) (*PreparedCheckpoint, error) {
	if err := VerifyExclusiveState(ctx, spec, base, false); err != nil {
		return nil, err
	}
	ref, err := CheckpointRefName(spec.RunID, id)
	if err != nil {
		return nil, err
	}
	path := spec.WorktreePath
	digest, err := InspectionDigest(ctx, path)
	if err != nil {
		return nil, err
	}
	index, err := gitLine(ctx, path, "write-tree")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(spec.RunDir, ".checkpoint-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	run := func(args ...string) ([]byte, error) {
		cmd := gitCommand(ctx, path, args...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		return runGit(cmd, args[0])
	}
	if _, err = run("read-tree", base); err != nil {
		return nil, err
	}
	if _, err = run("add", "-A", "--", "."); err != nil {
		return nil, err
	}
	tree, err := run("write-tree")
	if err != nil {
		return nil, err
	}
	sha := base
	parentTree, err := gitLine(ctx, path, "rev-parse", base+"^{tree}")
	if err != nil {
		return nil, err
	}
	target := string(bytes.TrimSpace(tree))
	if index != parentTree && index != target {
		return nil, errors.New("unconfirmed staged changes")
	}
	if target != parentTree {
		sha, err = gitLine(ctx, path, "commit-tree", target, "-p", base, "-m", message)
		if err != nil {
			return nil, err
		}
	}
	return &PreparedCheckpoint{Pin: CheckpointRef{ID: id, Ref: ref, CommitSHA: sha}, Digest: digest, Index: index}, nil
}

// InstallCheckpoint only updates the index and HEAD after the intended SHA
// is durable. A crash can leave the original index, the pin, or the new HEAD.
func InstallCheckpoint(ctx context.Context, spec WorktreeSpec, base string, refs []CheckpointRef, p PreparedCheckpoint) error {
	if err := VerifyExclusiveState(ctx, spec, base, false); err != nil {
		return err
	}
	if err := VerifyCheckpointRefs(ctx, spec, refs); err != nil {
		return err
	}
	path := spec.WorktreePath
	if d, err := InspectionDigest(ctx, path); err != nil || d != p.Digest {
		return errors.New("checkout changed before checkpoint")
	}
	if index, err := gitLine(ctx, path, "write-tree"); err != nil || index != p.Index {
		return errors.New("index changed before checkpoint")
	}
	if _, err := CreateCheckpointRef(ctx, spec, p.Pin.ID, p.Pin.CommitSHA); err != nil {
		return err
	}
	if base != p.Pin.CommitSHA {
		if _, err := git(ctx, path, "reset", "--mixed", "--no-recurse-submodules", p.Pin.CommitSHA, "--"); err != nil {
			return err
		}
	}
	if err := VerifyCheckpointRefs(ctx, spec, append(append([]CheckpointRef{}, refs...), p.Pin)); err != nil {
		return err
	}
	return VerifyExclusiveState(ctx, spec, p.Pin.CommitSHA, true)
}

func CaptureAttemptState(ctx context.Context, spec WorktreeSpec, base string) (GitStateSnapshot, error) {
	return captureGitState(ctx, spec, base, false)
}
