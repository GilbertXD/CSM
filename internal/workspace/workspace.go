// Package workspace manages CSM's secondary Git worktrees and code commits.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type RepoInfo struct {
	IsGitRepo            bool
	RepoRoot             string
	BaseBranch           string
	BaseCommit           string
	MainRepoDirtyAtStart bool
	MainRepoDirtyCount   int
}

type WorktreeSpec struct {
	RunID          string
	RunDir         string
	RepoRoot       string
	WorktreePath   string
	WorktreeGitDir string
	Branch         string
}

type DiffStat struct {
	FilesChanged int
	Insertions   int
	Deletions    int
	Files        []string
}

type CommitResult struct {
	CommitSHA string
	ParentSHA string
	EmptyDiff bool
	DiffStat  DiffStat
}

type DiffResult struct {
	Patch    string
	DiffStat DiffStat
}

// CheckpointRef describes an expected private Git ref pinning a code checkpoint.
// An empty Ref represents a legacy schema 6 checkpoint created before ref pinning.
type CheckpointRef struct {
	ID        string
	Ref       string
	CommitSHA string
}

type GitStateViolationError struct {
	Reason string
}

func (e *GitStateViolationError) Error() string   { return "git_state_violation: " + e.Reason }
func (*GitStateViolationError) ErrorCode() string { return "git_state_violation" }

var (
	runIDPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	checkpointIDPattern = regexp.MustCompile(`^cp-[0-9]{3,}$`)
	commitPattern       = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// CheckpointRefName returns the private Git ref for one run's code checkpoint.
func CheckpointRefName(runID, checkpointID string) (string, error) {
	if !runIDPattern.MatchString(runID) {
		return "", fmt.Errorf("invalid run ID %q", runID)
	}
	if !checkpointIDPattern.MatchString(checkpointID) || strings.TrimLeft(checkpointID[3:], "0") == "" {
		return "", fmt.Errorf("invalid code checkpoint ID %q", checkpointID)
	}
	return "refs/csm/" + runID + "/checkpoints/" + checkpointID, nil
}

func checkpointRefPrefix(runID string) string {
	return "refs/csm/" + runID + "/checkpoints/"
}

func InspectRepo(ctx context.Context, dir string) (RepoInfo, error) {
	root, err := gitLine(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		if gitExit(err, 128) && strings.Contains(err.Error(), "fatal: not a git repository") {
			return RepoInfo{}, nil
		}
		return RepoInfo{}, err
	}
	root, err = canonicalDir(root)
	if err != nil {
		return RepoInfo{}, fmt.Errorf("resolve repository root: %w", err)
	}
	head, err := gitLine(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return RepoInfo{}, fmt.Errorf("repository requires a committed HEAD: %w", err)
	}
	branch, err := gitLine(ctx, root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil && !gitExit(err, 1) {
		return RepoInfo{}, err
	}
	status, err := gitStatus(ctx, root)
	if err != nil {
		return RepoInfo{}, err
	}
	count := 0
	if len(status) != 0 {
		records := bytes.Split(status[:len(status)-1], []byte{0})
		for i := 0; i < len(records); i++ {
			count++
			// Porcelain v1 emits a second NUL-delimited path for a rename or copy.
			if bytes.ContainsAny(records[i][:2], "RC") {
				i++
			}
		}
	}
	return RepoInfo{
		IsGitRepo: true, RepoRoot: root, BaseBranch: strings.TrimPrefix(branch, "refs/heads/"), BaseCommit: head,
		MainRepoDirtyAtStart: count > 0, MainRepoDirtyCount: count,
	}, nil
}

func CreateWorktree(ctx context.Context, repoRoot, runDir, runID, baseCommit string) (WorktreeSpec, error) {
	if !runIDPattern.MatchString(runID) {
		return WorktreeSpec{}, fmt.Errorf("invalid run ID %q", runID)
	}
	root, err := canonicalDir(repoRoot)
	if err != nil {
		return WorktreeSpec{}, fmt.Errorf("resolve repository root: %w", err)
	}
	dir, err := canonicalDir(runDir)
	if err != nil {
		return WorktreeSpec{}, fmt.Errorf("resolve run directory: %w", err)
	}
	spec, err := PlanWorktree(ctx, root, dir, runID, baseCommit)
	if err != nil {
		return WorktreeSpec{}, err
	}
	// Git checks that the branch is new with -b, including concurrent additions.
	if _, err := git(ctx, root, "worktree", "add", "-b", spec.Branch, spec.WorktreePath, baseCommit); err != nil {
		return WorktreeSpec{}, err
	}
	spec.WorktreeGitDir, err = worktreeGitDir(ctx, spec.WorktreePath)
	if err != nil {
		return WorktreeSpec{}, gitViolation("identify worktree .git: %v", err)
	}
	if err := VerifyExclusiveState(ctx, spec, baseCommit, true); err != nil {
		return WorktreeSpec{}, err
	}
	return spec, nil
}

// PlanWorktree checks a prospective checkout without creating Git refs or directories.
func PlanWorktree(ctx context.Context, root, dir, runID, baseCommit string) (WorktreeSpec, error) {
	if !runIDPattern.MatchString(runID) {
		return WorktreeSpec{}, errors.New("invalid run ID")
	}
	spec := WorktreeSpec{
		RunID: runID, RunDir: dir, RepoRoot: root,
		WorktreePath: filepath.Join(dir, "worktree"), Branch: "csm/" + runID,
	}
	if err := requireAbsent(spec.WorktreePath); err != nil {
		return WorktreeSpec{}, err
	}
	if err := requireCommit(ctx, root, baseCommit); err != nil {
		return WorktreeSpec{}, fmt.Errorf("validate base commit: %w", err)
	}
	existingRefs, err := git(ctx, root, "for-each-ref", "--format=%(refname)", "refs/csm/"+runID+"/")
	if err != nil {
		return WorktreeSpec{}, fmt.Errorf("inspect existing checkpoint refs: %w", err)
	}
	if len(bytes.TrimSpace(existingRefs)) != 0 {
		return WorktreeSpec{}, fmt.Errorf("private checkpoint refs already exist for run %q", runID)
	}
	refs, err := git(ctx, root, "for-each-ref", "--format=%(refname)", "refs/heads/"+spec.Branch)
	if err != nil {
		return WorktreeSpec{}, err
	}
	if len(bytes.TrimSpace(refs)) != 0 {
		return WorktreeSpec{}, fmt.Errorf("delivery branch already exists for run %q", runID)
	}
	return spec, nil
}

// VerifyExclusiveState checks the recorded identity of the worktree and its HEAD.
func VerifyExclusiveState(ctx context.Context, spec WorktreeSpec, expectedHEAD string, requireClean bool) error {
	if !commitPattern.MatchString(expectedHEAD) {
		return gitViolation("invalid expected HEAD %q", expectedHEAD)
	}
	return verifyExclusiveState(ctx, spec, expectedHEAD, requireClean)
}

func verifyExclusiveState(ctx context.Context, spec WorktreeSpec, expectedHEAD string, requireClean bool) error {
	if !runIDPattern.MatchString(spec.RunID) || spec.Branch != "csm/"+spec.RunID {
		return gitViolation("invalid managed branch %q", spec.Branch)
	}
	if !filepath.IsAbs(spec.RunDir) || spec.WorktreePath != filepath.Join(spec.RunDir, "worktree") ||
		!isCanonicalDir(spec.RunDir) || !isCanonicalDir(spec.WorktreePath) ||
		!isCanonicalDir(spec.RepoRoot) || spec.WorktreePath == spec.RepoRoot {
		return gitViolation("invalid managed worktree path %q", spec.WorktreePath)
	}

	registeredHEAD, err := registeredWorktreeHEAD(ctx, spec)
	if err != nil {
		return err
	}
	gitDir, err := worktreeGitDir(ctx, spec.WorktreePath)
	if err != nil {
		return gitViolation("identify worktree .git: %v", err)
	}
	if gitDir != spec.WorktreeGitDir {
		return gitViolation("worktree gitdir is %q, expected %q", gitDir, spec.WorktreeGitDir)
	}
	repoCommonDir, err := commonGitDir(ctx, spec.RepoRoot)
	if err != nil {
		return gitViolation("identify repository common gitdir: %v", err)
	}
	worktreeCommonDir, err := commonGitDir(ctx, spec.WorktreePath)
	if err != nil {
		return gitViolation("identify worktree common gitdir: %v", err)
	}
	if worktreeCommonDir != repoCommonDir || filepath.Dir(gitDir) != filepath.Join(repoCommonDir, "worktrees") {
		return gitViolation("worktree gitdir does not belong to repository %q", spec.RepoRoot)
	}
	topLevel, err := gitLine(ctx, spec.WorktreePath, "rev-parse", "--show-toplevel")
	if err != nil {
		return gitViolation("resolve worktree root: %v", err)
	}
	topLevel, err = canonicalDir(topLevel)
	if err != nil || topLevel != spec.WorktreePath {
		return gitViolation("Git working directory does not match managed path %q", spec.WorktreePath)
	}
	for _, name := range []string{
		"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG",
		"rebase-merge", "rebase-apply", "sequencer",
	} {
		if err := requireAbsent(filepath.Join(gitDir, name)); err != nil {
			return gitViolation("worktree has an in-progress or unreadable Git operation: %v", err)
		}
	}
	branch, err := gitLine(ctx, spec.WorktreePath, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || branch != "refs/heads/"+spec.Branch {
		return gitViolation("worktree HEAD is not attached to %q", spec.Branch)
	}
	head, err := gitLine(ctx, spec.WorktreePath, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return gitViolation("resolve worktree HEAD: %v", err)
	}
	if head != registeredHEAD {
		return gitViolation("worktree HEAD %s disagrees with Git registration %s", head, registeredHEAD)
	}
	if expectedHEAD != "" && head != expectedHEAD {
		return gitViolation("worktree HEAD is %s, expected %s", head, expectedHEAD)
	}
	if requireClean {
		status, err := gitStatus(ctx, spec.WorktreePath)
		if err != nil {
			return gitViolation("inspect worktree status: %v", err)
		}
		if len(status) != 0 {
			return gitViolation("worktree %q is dirty", spec.WorktreePath)
		}
	}
	return nil
}

// GitStateSnapshot also detects Git history operations that restore the original
// HEAD or branch before the Builder exits.
type GitStateSnapshot struct {
	gitFile, gitDir os.FileInfo
	gitFileDigest   [sha256.Size]byte
	headLog         [sha256.Size]byte
	branchLog       [sha256.Size]byte
	checkpointRefs  [sha256.Size]byte
}

func CaptureGitState(ctx context.Context, spec WorktreeSpec, expectedHEAD string) (GitStateSnapshot, error) {
	return captureGitState(ctx, spec, expectedHEAD, true)
}

func (before GitStateSnapshot) VerifyUnchanged(ctx context.Context, spec WorktreeSpec, expectedHEAD string) error {
	after, err := captureGitState(ctx, spec, expectedHEAD, false)
	if err != nil {
		return err
	}
	if !os.SameFile(before.gitFile, after.gitFile) || !os.SameFile(before.gitDir, after.gitDir) ||
		before.gitFileDigest != after.gitFileDigest || before.headLog != after.headLog ||
		before.branchLog != after.branchLog || before.checkpointRefs != after.checkpointRefs {
		return gitViolation("worktree Git identity, reflog, or checkpoint refs changed during Builder execution")
	}
	return nil
}

func captureGitState(ctx context.Context, spec WorktreeSpec, expectedHEAD string, requireClean bool) (GitStateSnapshot, error) {
	if err := VerifyExclusiveState(ctx, spec, expectedHEAD, requireClean); err != nil {
		return GitStateSnapshot{}, err
	}
	gitPath := filepath.Join(spec.WorktreePath, ".git")
	gitFile, err := os.Lstat(gitPath)
	if err != nil {
		return GitStateSnapshot{}, gitViolation("inspect worktree .git file: %v", err)
	}
	pointer, err := readGitMetadata(gitPath)
	if err != nil {
		return GitStateSnapshot{}, gitViolation("read worktree .git file: %v", err)
	}
	gitDir, err := os.Stat(spec.WorktreeGitDir)
	if err != nil {
		return GitStateSnapshot{}, gitViolation("inspect worktree gitdir: %v", err)
	}
	headLog, err := git(ctx, spec.WorktreePath, "reflog", "show", "--format=%H%x00%gs", "HEAD")
	if err != nil {
		return GitStateSnapshot{}, gitViolation("read worktree HEAD reflog: %v", err)
	}
	branchLog, err := git(ctx, spec.WorktreePath, "reflog", "show", "--format=%H%x00%gs", "refs/heads/"+spec.Branch)
	if err != nil {
		return GitStateSnapshot{}, gitViolation("read worktree branch reflog: %v", err)
	}
	cpRefs, err := git(ctx, spec.RepoRoot, "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/csm/"+spec.RunID+"/")
	if err != nil {
		return GitStateSnapshot{}, gitViolation("read private checkpoint refs: %v", err)
	}
	return GitStateSnapshot{
		gitFile: gitFile, gitDir: gitDir, gitFileDigest: sha256.Sum256(pointer),
		headLog: sha256.Sum256(headLog), branchLog: sha256.Sum256(branchLog),
		checkpointRefs: sha256.Sum256(cpRefs),
	}, nil
}

// CreateCheckpointRef atomically creates a private GC-protecting ref for a code
// checkpoint commit. It fails closed if the ref already exists.
func CreateCheckpointRef(ctx context.Context, spec WorktreeSpec, checkpointID, commitSHA string) (string, error) {
	ref, err := CheckpointRefName(spec.RunID, checkpointID)
	if err != nil {
		return "", err
	}
	if !isCanonicalDir(spec.RepoRoot) {
		return "", gitViolation("invalid repository root %q", spec.RepoRoot)
	}
	if err := requireCommit(ctx, spec.RepoRoot, commitSHA); err != nil {
		return "", fmt.Errorf("validate checkpoint commit: %w", err)
	}
	if _, err := git(ctx, spec.RepoRoot, "update-ref", ref, commitSHA, ""); err != nil {
		return "", gitViolation("create checkpoint ref %q: %v", ref, err)
	}
	resolved, err := gitLine(ctx, spec.RepoRoot, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", gitViolation("verify checkpoint ref %q: %v", ref, err)
	}
	if resolved != commitSHA {
		return "", gitViolation("checkpoint ref %q resolves to %s, expected %s", ref, resolved, commitSHA)
	}
	return ref, nil
}

// VerifyCheckpointRefs confirms that every ref-pinned checkpoint in the manifest
// resolves strictly to its recorded commit SHA and that no undocumented refs
// exist under refs/csm/<run_id>/checkpoints/. Legacy checkpoints with an empty
// Ref do not require a Git ref.
func VerifyCheckpointRefs(ctx context.Context, spec WorktreeSpec, expected []CheckpointRef) error {
	if !runIDPattern.MatchString(spec.RunID) {
		return gitViolation("invalid run ID %q", spec.RunID)
	}
	if !isCanonicalDir(spec.RepoRoot) {
		return gitViolation("invalid repository root %q", spec.RepoRoot)
	}
	prefix := checkpointRefPrefix(spec.RunID)
	output, err := git(ctx, spec.RepoRoot, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(objecttype)", prefix)
	if err != nil {
		return gitViolation("list checkpoint refs under %q: %v", prefix, err)
	}
	type refTarget struct {
		sha  string
		kind string
	}
	actual := make(map[string]refTarget)
	for _, line := range strings.Split(strings.TrimSuffix(string(output), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x00")
		if len(parts) != 3 {
			return gitViolation("unexpected checkpoint ref record %q", line)
		}
		actual[parts[0]] = refTarget{sha: parts[1], kind: parts[2]}
	}
	accounted := make(map[string]struct{}, len(expected))
	for _, item := range expected {
		wantRef, err := CheckpointRefName(spec.RunID, item.ID)
		if err != nil {
			return gitViolation("invalid expected checkpoint %q: %v", item.ID, err)
		}
		if item.Ref == "" {
			continue
		}
		if item.Ref != wantRef {
			return gitViolation("checkpoint %s has unexpected git ref %q, expected %q", item.ID, item.Ref, wantRef)
		}
		if !commitPattern.MatchString(item.CommitSHA) {
			return gitViolation("checkpoint %s has invalid commit SHA %q", item.ID, item.CommitSHA)
		}
		target, ok := actual[item.Ref]
		if !ok {
			return gitViolation("missing checkpoint ref %q for %s (%s)", item.Ref, item.ID, item.CommitSHA)
		}
		if target.kind != "commit" || target.sha != item.CommitSHA {
			return gitViolation("checkpoint ref %q points to %s (%s), expected commit %s", item.Ref, target.sha, target.kind, item.CommitSHA)
		}
		accounted[item.Ref] = struct{}{}
	}
	for ref := range actual {
		if _, ok := accounted[ref]; !ok {
			return gitViolation("unexpected checkpoint ref %q is not recorded in checkpoints.json", ref)
		}
	}
	return nil
}

func CommitCheckpoint(ctx context.Context, spec WorktreeSpec, expectedHEAD, message string) (CommitResult, error) {
	if err := VerifyExclusiveState(ctx, spec, expectedHEAD, false); err != nil {
		return CommitResult{}, err
	}
	status, err := gitStatus(ctx, spec.WorktreePath)
	if err != nil {
		return CommitResult{}, err
	}
	if len(status) == 0 {
		return CommitResult{CommitSHA: expectedHEAD, ParentSHA: expectedHEAD, EmptyDiff: true}, nil
	}
	if _, err := git(ctx, spec.WorktreePath, "add", "-A", "--", "."); err != nil {
		return CommitResult{}, err
	}
	if _, err := git(ctx, spec.WorktreePath, "commit", "--no-verify", "--no-gpg-sign", "-m", message); err != nil {
		return CommitResult{}, err
	}
	head, err := gitLine(ctx, spec.WorktreePath, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return CommitResult{}, err
	}
	parent, err := gitLine(ctx, spec.WorktreePath, "show", "-s", "--format=%P", head, "--")
	if err != nil {
		return CommitResult{}, err
	}
	if parent != expectedHEAD {
		return CommitResult{}, gitViolation("checkpoint parent is %q, expected %s", parent, expectedHEAD)
	}
	if err := VerifyExclusiveState(ctx, spec, head, true); err != nil {
		return CommitResult{}, err
	}
	stat, err := DiffStatBetween(ctx, spec, expectedHEAD, head)
	if err != nil {
		return CommitResult{}, err
	}
	return CommitResult{CommitSHA: head, ParentSHA: parent, DiffStat: stat}, nil
}

func Rollback(ctx context.Context, spec WorktreeSpec, targetSHA, expectedCurrentHEAD string) error {
	if err := VerifyExclusiveState(ctx, spec, expectedCurrentHEAD, false); err != nil {
		return err
	}
	if err := requireCommit(ctx, spec.WorktreePath, targetSHA); err != nil {
		return fmt.Errorf("validate rollback commit: %w", err)
	}
	if _, err := git(ctx, spec.WorktreePath, "reset", "--hard", "--no-recurse-submodules", targetSHA, "--"); err != nil {
		return err
	}
	if _, err := git(ctx, spec.WorktreePath, "clean", "-fd", "--"); err != nil {
		return err
	}
	return VerifyExclusiveState(ctx, spec, targetSHA, true)
}

func DiffStatBetween(ctx context.Context, spec WorktreeSpec, fromSHA, toSHA string) (DiffStat, error) {
	data, err := gitDiff(ctx, spec, fromSHA, toSHA, "--numstat", "-z")
	if err != nil {
		return DiffStat{}, err
	}
	return parseNumstat(data)
}

func DiffBetween(ctx context.Context, spec WorktreeSpec, fromSHA, toSHA string) (DiffResult, error) {
	patch, err := gitDiff(ctx, spec, fromSHA, toSHA, "--binary", "--src-prefix=a/", "--dst-prefix=b/")
	if err != nil {
		return DiffResult{}, err
	}
	stat, err := DiffStatBetween(ctx, spec, fromSHA, toSHA)
	if err != nil {
		return DiffResult{}, err
	}
	return DiffResult{Patch: string(patch), DiffStat: stat}, nil
}

func CleanupWorktree(ctx context.Context, spec WorktreeSpec) error {
	if err := verifyExclusiveState(ctx, spec, "", true); err != nil {
		return err
	}
	return removeWorktree(ctx, spec)
}

// CleanupWorktreeWithOptions checks the recorded HEAD and private checkpoint
// refs before removing the managed worktree. It leaves all refs in place.
func CleanupWorktreeWithOptions(ctx context.Context, spec WorktreeSpec, expectedHEAD string, allowDirty bool, refs ...CheckpointRef) error {
	if err := CheckCleanup(ctx, spec, expectedHEAD, allowDirty, refs...); err != nil {
		return err
	}
	return removeWorktree(ctx, spec)
}

// CheckCleanup allows preflighting all trees before removing the first one.
func CheckCleanup(ctx context.Context, spec WorktreeSpec, expectedHEAD string, allowDirty bool, refs ...CheckpointRef) error {
	if err := VerifyExclusiveState(ctx, spec, expectedHEAD, !allowDirty); err != nil {
		return err
	}
	if err := VerifyCheckpointRefs(ctx, spec, refs); err != nil {
		return err
	}
	if !allowDirty {
		if err := CheckAutomaticCleanup(ctx, spec); err != nil {
			return err
		}
	}
	return nil
}

func removeWorktree(ctx context.Context, spec WorktreeSpec) error {
	if _, err := git(ctx, spec.RepoRoot, "worktree", "remove", "--force", spec.WorktreePath); err != nil {
		return err
	}
	return requireAbsent(spec.WorktreePath)
}

const MaxDirtyPatchBytes = 4 * 1024 * 1024

type DirtyPatchResult struct {
	TreeSHA                             string
	Dirty                               bool
	Patch                               []byte
	PatchStatus, PatchSHA256            string
	Modified, Added, Deleted, Untracked []string
	DiffStat                            DiffStat
}

// CaptureDirtyPatch snapshots tracked and non-ignored untracked changes using
// a private index, leaving the actual index and worktree untouched.
func CaptureDirtyPatch(ctx context.Context, spec WorktreeSpec, expectedHEAD string, maxBytes int) (DirtyPatchResult, error) {
	result := DirtyPatchResult{PatchStatus: "empty", PatchSHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}
	if err := VerifyExclusiveState(ctx, spec, expectedHEAD, false); err != nil {
		return result, err
	}
	status, err := gitStatus(ctx, spec.WorktreePath)
	if err != nil || len(status) == 0 {
		return result, err
	}
	result.Dirty = true
	for entry := range bytes.SplitSeq(status, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("?? ")) {
			result.Untracked = append(result.Untracked, string(entry[3:]))
		}
	}
	temp, err := os.MkdirTemp(spec.RunDir, ".patch-index-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(temp)
	index := filepath.Join(temp, "index")
	actual, err := os.ReadFile(filepath.Join(spec.WorktreeGitDir, "index"))
	if err != nil {
		return result, err
	}
	if err := os.WriteFile(index, actual, 0o600); err != nil {
		return result, err
	}
	command := func(args ...string) *exec.Cmd {
		cmd := gitCommand(ctx, spec.WorktreePath, args...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
		return cmd
	}
	// A single patch cannot represent both index and worktree versions of
	// the same path. Refuse to erase staged content absent from the patch.
	staged, err := git(ctx, spec.WorktreePath, "diff", "--cached", "--no-renames", "--name-only", "-z", expectedHEAD, "--")
	if err != nil {
		return result, err
	}
	unstaged, err := git(ctx, spec.WorktreePath, "diff", "--no-renames", "--name-only", "-z", "--ignore-submodules=none", "--")
	if err != nil {
		return result, err
	}
	unstagedNames := make(map[string]bool)
	for name := range bytes.SplitSeq(unstaged, []byte{0}) {
		unstagedNames[string(name)] = true
	}
	for name := range bytes.SplitSeq(staged, []byte{0}) {
		if len(name) != 0 && unstagedNames[string(name)] {
			return result, fmt.Errorf("cannot capture differing staged and unstaged versions of %q in one patch", name)
		}
	}
	if _, err := runGit(command("add", "-A", "--", "."), "add"); err != nil {
		return result, err
	}
	diff := func(options ...string) *exec.Cmd {
		args := []string{"diff", "--cached", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative", "--no-renames", "--ignore-submodules=none", "--src-prefix=a/", "--dst-prefix=b/"}
		args = append(args, options...)
		return command(append(args, expectedHEAD, "--")...)
	}
	stats, err := runGit(diff("--numstat", "-z"), "diff")
	if err != nil {
		return result, err
	}
	result.DiffStat, err = parseNumstat(stats)
	if err != nil {
		return result, err
	}
	raw, err := runGit(diff("--raw", "-z"), "diff")
	if err != nil {
		return result, err
	}
	for len(raw) != 0 {
		header, rest, _ := bytes.Cut(raw, []byte{0})
		name, rest, ok := bytes.Cut(rest, []byte{0})
		fields := bytes.Fields(header)
		if !ok || len(fields) != 5 {
			return result, errors.New("invalid Git raw diff record")
		}
		if string(fields[0]) == ":160000" || string(fields[1]) == "160000" {
			return result, fmt.Errorf("cannot capture nested repository content for %q", name)
		}
		switch string(fields[4]) {
		case "A":
			result.Added = append(result.Added, string(name))
		case "D":
			result.Deleted = append(result.Deleted, string(name))
		default:
			result.Modified = append(result.Modified, string(name))
		}
		raw = rest
	}
	if maxBytes <= 0 {
		maxBytes = MaxDirtyPatchBytes
	}
	patch := boundedPatch{limit: maxBytes}
	cmd := diff("--binary")
	cmd.Stdout = &patch
	if _, err := runGit(cmd, "diff"); err != nil {
		return result, err
	}
	if patch.data.Len() == 0 {
		return result, errors.New("dirty worktree produced an empty patch")
	}
	tree, err := runGit(command("write-tree"), "write-tree")
	if err != nil {
		return result, err
	}
	result.TreeSHA = strings.TrimSpace(string(tree))
	result.Patch = patch.data.Bytes()
	result.PatchSHA256 = fmt.Sprintf("%x", sha256.Sum256(result.Patch))
	result.PatchStatus = "complete"
	if patch.truncated {
		result.PatchStatus = "truncated"
	}
	return result, nil
}

type boundedPatch struct {
	data      bytes.Buffer
	limit     int
	truncated bool
}

func (p *boundedPatch) Write(data []byte) (int, error) {
	n := min(p.limit-p.data.Len(), len(data))
	p.truncated = p.truncated || n < len(data)
	_, _ = p.data.Write(data[:n])
	return len(data), nil
}

func canonicalDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", canonical)
	}
	return canonical, nil
}

func isCanonicalDir(path string) bool {
	canonical, err := canonicalDir(path)
	return err == nil && canonical == path
}

func worktreeGitDir(ctx context.Context, path string) (string, error) {
	dotGit := filepath.Join(path, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q must be a regular file", dotGit)
	}
	dir, err := gitLine(ctx, path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return canonicalDir(dir)
}

func commonGitDir(ctx context.Context, path string) (string, error) {
	dir, err := gitLine(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return canonicalDir(dir)
}

func registeredWorktreeHEAD(ctx context.Context, spec WorktreeSpec) (string, error) {
	output, err := git(ctx, spec.RepoRoot, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", gitViolation("list Git worktree registrations: %v", err)
	}
	// Porcelain lists the main worktree first and separates records with an
	// empty field. -z preserves whitespace and newlines in paths.
	records := strings.Split(string(output), "\x00\x00")
	for _, record := range records[1:] {
		fields := strings.Split(record, "\x00")
		path, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok || filepath.FromSlash(path) != spec.WorktreePath {
			continue
		}
		var head, branch string
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "HEAD":
				head = value
			case "branch":
				branch = value
			}
		}
		if commitPattern.MatchString(head) && branch == "refs/heads/"+spec.Branch {
			return head, nil
		}
		break
	}
	return "", gitViolation("%q is not a registered secondary worktree on %q", spec.WorktreePath, spec.Branch)
}

func requireAbsent(path string) error {
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return fmt.Errorf("%q already exists", path)
}

func requireCommit(ctx context.Context, path, sha string) error {
	if !commitPattern.MatchString(sha) {
		return fmt.Errorf("%q is not a full commit SHA", sha)
	}
	kind, err := gitLine(ctx, path, "cat-file", "-t", sha)
	if err != nil {
		return err
	}
	if kind != "commit" {
		return fmt.Errorf("%s identifies a %s, expected a commit", sha, kind)
	}
	return nil
}

func gitStatus(ctx context.Context, path string) ([]byte, error) {
	return git(ctx, path, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
}

func gitDiff(ctx context.Context, spec WorktreeSpec, fromSHA, toSHA string, options ...string) ([]byte, error) {
	if !commitPattern.MatchString(fromSHA) || !commitPattern.MatchString(toSHA) {
		return nil, errors.New("diff endpoints must be full commit SHAs")
	}
	if err := requireCommit(ctx, spec.RepoRoot, fromSHA); err != nil {
		return nil, fmt.Errorf("commit %s is unavailable in Git repository (it may have been pruned by Git GC): %w", fromSHA, err)
	}
	if err := requireCommit(ctx, spec.RepoRoot, toSHA); err != nil {
		return nil, fmt.Errorf("commit %s is unavailable in Git repository (it may have been pruned by Git GC): %w", toSHA, err)
	}
	args := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative", "--find-renames", "--ignore-submodules=none"}
	args = append(args, options...)
	args = append(args, fromSHA, toSHA, "--")
	// The commit objects live in the shared repository after worktree cleanup.
	return git(ctx, spec.RepoRoot, args...)
}

func parseNumstat(data []byte) (DiffStat, error) {
	var stat DiffStat
	for len(data) != 0 {
		record, rest, ok := bytes.Cut(data, []byte{0})
		parts := bytes.SplitN(record, []byte{'\t'}, 3)
		if !ok || len(parts) != 3 {
			return DiffStat{}, errors.New("invalid Git numstat record")
		}
		path := parts[2]
		if len(path) == 0 {
			// A rename has an empty path field followed by old and new paths.
			_, rest, ok = bytes.Cut(rest, []byte{0})
			if !ok {
				return DiffStat{}, errors.New("invalid Git numstat rename source")
			}
			path, rest, ok = bytes.Cut(rest, []byte{0})
			if !ok || len(path) == 0 {
				return DiffStat{}, errors.New("invalid Git numstat rename destination")
			}
		}
		if string(parts[0]) != "-" || string(parts[1]) != "-" {
			added, addErr := strconv.Atoi(string(parts[0]))
			deleted, deleteErr := strconv.Atoi(string(parts[1]))
			if addErr != nil || deleteErr != nil || added < 0 || deleted < 0 {
				return DiffStat{}, errors.New("invalid Git numstat line count")
			}
			stat.Insertions += added
			stat.Deletions += deleted
		}
		stat.Files = append(stat.Files, string(path))
		data = rest
	}
	stat.FilesChanged = len(stat.Files)
	return stat, nil
}

func gitViolation(format string, args ...any) error {
	return &GitStateViolationError{Reason: fmt.Sprintf(format, args...)}
}

func gitExit(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

func gitLine(ctx context.Context, dir string, args ...string) (string, error) {
	data, err := git(ctx, dir, args...)
	return strings.TrimSuffix(string(data), "\n"), err
}

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	config := []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false",
		"-c", "core.logAllRefUpdates=true",
		"-c", "gc.auto=0",
		"-c", "log.showSignature=false",
		"-c", "maintenance.auto=false",
	}
	if runtime.GOOS == "windows" {
		// Git for Windows uses /dev/null in its own configuration. "NUL"
		// is also a relative repository path to Git's hooks subsystem.
		config[1] = "core.hooksPath=/dev/null"
		config = append(config, "-c", "core.longpaths=true")
	}
	cmd := exec.CommandContext(ctx, "git", append(config, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1",
		"GIT_AUTHOR_NAME=CSM Checkpoint", "GIT_AUTHOR_EMAIL=csm@local",
		"GIT_COMMITTER_NAME=CSM Checkpoint", "GIT_COMMITTER_EMAIL=csm@local",
	}
	if runtime.GOOS == "windows" {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "TEMP="+os.TempDir(), "TMP="+os.TempDir())
	}
	return cmd
}

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return runGit(gitCommand(ctx, dir, args...), args[0])
}

func runGit(cmd *exec.Cmd, operation string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	var output bytes.Buffer
	if cmd.Stdout == nil {
		cmd.Stdout = &output
	}
	err := cmd.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("git %s: %w: %s", operation, err, detail)
		}
		return nil, fmt.Errorf("git %s: %w", operation, err)
	}
	return output.Bytes(), nil
}

// VerificationSnapshot captures the managed checkout and Git state observable
// at verification boundaries. The shared repository may hold unrelated files.
type VerificationSnapshot struct {
	git     GitStateSnapshot
	content [sha256.Size]byte
	gitData [sha256.Size]byte
}

func CaptureVerificationState(ctx context.Context, spec WorktreeSpec, head string) (VerificationSnapshot, error) {
	state, err := CaptureGitState(ctx, spec, head)
	if err != nil {
		return VerificationSnapshot{}, err
	}
	content, err := verificationContentDigest(ctx, spec.WorktreePath)
	if err != nil {
		return VerificationSnapshot{}, err
	}
	gitData, err := verificationGitDigest(ctx, spec)
	return VerificationSnapshot{git: state, content: content, gitData: gitData}, err
}

func (before VerificationSnapshot) VerifyUnchanged(ctx context.Context, spec WorktreeSpec, head string) error {
	if err := before.git.VerifyUnchanged(ctx, spec, head); err != nil {
		return err
	}
	if err := VerifyExclusiveState(ctx, spec, head, true); err != nil {
		return err
	}
	content, err := verificationContentDigest(ctx, spec.WorktreePath)
	if err != nil {
		return err
	}
	gitData, err := verificationGitDigest(ctx, spec)
	if err != nil {
		return err
	}
	if before.content != content || before.gitData != gitData {
		return gitViolation("checkout content or Git state changed during verification")
	}
	return nil
}

func verificationContentDigest(ctx context.Context, root string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	names, err := git(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return zero, err
	}
	return digestPaths(ctx, root, bytes.Split(names, []byte{0}))
}

func verificationGitDigest(ctx context.Context, spec WorktreeSpec) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	common, err := commonGitDir(ctx, spec.WorktreePath)
	if err != nil {
		return zero, err
	}
	worktree, err := digestPaths(ctx, spec.WorktreeGitDir, [][]byte{
		[]byte("HEAD"), []byte("index"), []byte("config.worktree"), []byte("ORIG_HEAD"),
		[]byte("FETCH_HEAD"), []byte("commondir"), []byte("gitdir"),
	})
	if err != nil {
		return zero, err
	}
	config, err := digestPaths(ctx, common, [][]byte{[]byte("config"), []byte("info/exclude")})
	if err != nil {
		return zero, err
	}
	refs, err := git(ctx, spec.WorktreePath, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)")
	if err != nil {
		return zero, err
	}
	digest := sha256.New()
	digest.Write(worktree[:])
	digest.Write(config[:])
	digest.Write(refs)
	return [sha256.Size]byte(digest.Sum(nil)), nil
}

func digestPaths(ctx context.Context, root string, names [][]byte) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	digest := sha256.New()
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if len(name) == 0 {
			continue
		}
		path := filepath.Join(root, string(name))
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(digest, "%q missing\n", name)
			continue
		}
		if err != nil {
			return zero, err
		}
		fmt.Fprintf(digest, "%q %v\n", name, info.Mode())
		switch {
		case info.Mode().IsRegular():
			file, err := os.Open(path)
			if err != nil {
				return zero, err
			}
			hash := sha256.New()
			_, readErr := io.Copy(hash, file)
			if err := errors.Join(readErr, file.Close()); err != nil {
				return zero, err
			}
			digest.Write(hash.Sum(nil))
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return zero, err
			}
			fmt.Fprintf(digest, "%q\n", target)
		}
	}
	return [sha256.Size]byte(digest.Sum(nil)), nil
}

// InspectionDigest records the checkout for subprocess-free inspection of a
// paused or terminal run. It includes ignored files already in the checkout.
func InspectionDigest(ctx context.Context, root string) (string, error) {
	return contentDigest(ctx, root, true)
}

func contentDigest(ctx context.Context, root string, excludeGit bool) (string, error) {
	var names [][]byte
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if excludeGit && rel == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Empty directories have no Git worktree state.
		if !entry.IsDir() {
			names = append(names, []byte(rel))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sum, err := digestPaths(ctx, root, names)
	return fmt.Sprintf("%x", sum), err
}

// VerifySavedInspection checks local checkout evidence and loose/packed refs
// without Git. Mutable operations still verify Git's authoritative live state.
func VerifySavedInspection(ctx context.Context, spec WorktreeSpec, head, checkoutDigest, reftableDigest string, cleaned bool, expected []CheckpointRef) error {
	if cleaned {
		if _, err := os.Lstat(spec.WorktreePath); !errors.Is(err, os.ErrNotExist) {
			return gitViolation("the cleaned worktree path must be absent")
		}
	} else {
		if !isCanonicalDir(spec.WorktreePath) || !isCanonicalDir(spec.WorktreeGitDir) {
			return gitViolation("managed checkout or gitdir identity changed")
		}
		if !filePointsTo(filepath.Join(spec.WorktreePath, ".git"), "gitdir: ", spec.WorktreeGitDir) ||
			!filePointsTo(filepath.Join(spec.WorktreeGitDir, "gitdir"), "", filepath.Join(spec.WorktreePath, ".git")) {
			return gitViolation("managed worktree Git registration changed")
		}
		data, err := readGitMetadata(filepath.Join(spec.WorktreeGitDir, "HEAD"))
		if err != nil || strings.TrimSpace(string(data)) != "ref: refs/heads/"+spec.Branch {
			return gitViolation("managed checkout HEAD changed")
		}
		for _, state := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG", "rebase-merge", "rebase-apply", "sequencer"} {
			if err := requireAbsent(filepath.Join(spec.WorktreeGitDir, state)); err != nil {
				return gitViolation("worktree has an in-progress or unreadable Git operation: %v", err)
			}
		}
		digest, err := InspectionDigest(ctx, spec.WorktreePath)
		if err != nil || digest != checkoutDigest {
			return gitViolation("managed checkout differs from its saved inspection state")
		}
	}
	common := filepath.Dir(filepath.Dir(spec.WorktreeGitDir))
	if !cleaned && !filePointsTo(filepath.Join(spec.WorktreeGitDir, "commondir"), "", common) {
		return gitViolation("managed worktree common gitdir changed")
	}
	reftable, err := inspectionReftableDigest(ctx, common)
	if err != nil || reftable != reftableDigest {
		return gitViolation("reftable changed since saved inspection")
	}
	if reftable != "" {
		return nil
	}
	prefix := checkpointRefPrefix(spec.RunID)
	refs, err := inspectionRefs(common, prefix, "refs/heads/"+spec.Branch)
	if err != nil {
		return gitViolation("inspect worktree refs: %v", err)
	}
	if !cleaned && refs["refs/heads/"+spec.Branch] != head {
		return gitViolation("managed checkout branch differs from the expected HEAD")
	}
	delete(refs, "refs/heads/"+spec.Branch)
	for _, cp := range expected {
		if cp.Ref != "" && refs[cp.Ref] != cp.CommitSHA {
			return gitViolation("private checkpoint ref %s changed", cp.Ref)
		}
		delete(refs, cp.Ref)
	}
	if len(refs) > 0 {
		return gitViolation("found an unrecorded private checkpoint ref")
	}
	return nil
}

// InspectionReftableDigest fingerprints reftable storage for read-only audit.
// Live Git checks validate refs before reftable-backed runs resume or deliver.
func InspectionReftableDigest(ctx context.Context, worktreeGitDir string) (string, error) {
	return inspectionReftableDigest(ctx, filepath.Dir(filepath.Dir(worktreeGitDir)))
}

func inspectionReftableDigest(ctx context.Context, common string) (string, error) {
	dir := filepath.Join(common, "reftable")
	if _, err := os.Stat(filepath.Join(dir, "tables.list")); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return InspectionDigest(ctx, dir)
}

func readGitMetadata(path string) ([]byte, error) {
	file, err := isolation.OpenNoFollowRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

func filePointsTo(path, prefix, target string) bool {
	data, err := readGitMetadata(path)
	if err != nil {
		return false
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), prefix)
	if !filepath.IsAbs(value) {
		value = filepath.Join(filepath.Dir(path), value)
	}
	return ok && filepath.Clean(value) == target
}

func inspectionRefs(common, prefix, branch string) (map[string]string, error) {
	refs := make(map[string]string)
	packed, err := readGitMetadata(filepath.Join(common, "packed-refs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for line := range strings.SplitSeq(string(packed), "\n") {
		value, name, ok := strings.Cut(line, " ")
		if ok && (strings.HasPrefix(name, prefix) || name == branch) {
			refs[name] = value
		}
	}
	read := func(path, ref string) error {
		data, err := readGitMetadata(path)
		if err != nil {
			return err
		}
		refs[ref] = strings.TrimSpace(string(data))
		return nil
	}
	if err := read(filepath.Join(common, branch), branch); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	root := filepath.Join(common, prefix)
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		ref, err := filepath.Rel(common, path)
		if err != nil {
			return err
		}
		return read(path, filepath.ToSlash(ref))
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return refs, nil
}
