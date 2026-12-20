package workspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Landing moves only the named, checked-out local branch from Base to Commit.
// The managed checkout itself may already have been cleaned.
type Landing struct {
	Spec                 WorktreeSpec
	Branch, Base, Commit string
}

// These values are also written to the line-oriented update-ref protocol.
func (l Landing) validate(ctx context.Context) error {
	if l.Branch == "" || strings.HasPrefix(l.Branch, "-") || strings.HasPrefix(l.Branch, "csm/") ||
		!commitPattern.MatchString(l.Base) || !commitPattern.MatchString(l.Commit) ||
		!runIDPattern.MatchString(l.Spec.RunID) || l.Spec.Branch != "csm/"+l.Spec.RunID {
		return errors.New("expected a named local target, managed delivery branch and full commit IDs")
	}
	_, err := git(ctx, l.Spec.RepoRoot, "check-ref-format", "refs/heads/"+l.Branch)
	return err
}

// Check returns the current target HEAD. Only a replay at the exact delivery
// commit is allowed when the target has moved since the Run started.
func (l Landing) Check(ctx context.Context) (string, error) {
	if err := l.validate(ctx); err != nil {
		return "", err
	}
	root := l.Spec.RepoRoot
	common, err := commonGitDir(ctx, root)
	if err != nil || filepath.Dir(l.Spec.WorktreeGitDir) != filepath.Join(common, "worktrees") {
		return "", errors.New("delivery does not belong to the recorded project")
	}
	replacements, err := git(ctx, root, "for-each-ref", "--count=1", "refs/replace")
	if err != nil || len(replacements) > 0 || requireAbsent(filepath.Join(common, "info", "grafts")) != nil {
		return "", errors.New("cannot prove delivery history with grafts or replacement refs")
	}
	gitDir, err := gitLine(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil || !isCanonicalDir(gitDir) {
		return "", errors.New("cannot identify target Git directory")
	}
	for _, name := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG", "rebase-merge", "rebase-apply", "sequencer", "index.lock"} {
		if err := requireAbsent(filepath.Join(gitDir, name)); err != nil {
			return "", fmt.Errorf("target has an in-progress or unreadable Git operation: %w", err)
		}
	}
	for _, name := range []string{"index", "HEAD"} {
		if info, err := os.Lstat(filepath.Join(gitDir, name)); err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("expected a regular Git %s", name)
		}
	}
	attached, err := gitLine(ctx, root, "symbolic-ref", "--no-recurse", "--quiet", "HEAD")
	if err != nil || attached != "refs/heads/"+l.Branch {
		return "", fmt.Errorf("check out local branch %q in %s before landing", l.Branch, root)
	}
	repo, err := InspectRepo(ctx, root)
	if err != nil {
		return "", err
	}
	if repo.RepoRoot != root || repo.BaseBranch != l.Branch || repo.MainRepoDirtyAtStart {
		return "", errors.New("landing requires the clean original project on the specified branch")
	}
	if repo.BaseCommit != l.Base && repo.BaseCommit != l.Commit {
		return "", errors.New("target HEAD moved from the Run base; review and integrate manually")
	}
	if err := checkIndexFlags(ctx, root, false); err != nil {
		return "", err
	}
	ref := "refs/heads/" + l.Spec.Branch
	source, err := gitLine(ctx, root, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)", ref)
	if err != nil || source != ref+"\x00"+l.Commit+"\x00" {
		return "", errors.New("managed delivery branch missing or changed")
	}
	spec := l.Spec
	spec.WorktreePath = root
	if ok, err := IsAncestor(ctx, spec, l.Base, l.Commit); err != nil || !ok {
		return "", errors.New("delivery is not a fast-forward from the Run base")
	}
	if repo.BaseCommit != l.Commit {
		if err := l.checkPaths(ctx); err != nil {
			return "", err
		}
	}
	return repo.BaseCommit, nil
}

// Git status hides skip-worktree and assume-unchanged entries. Never risk a
// checkout or automatic cleanup when those flags could conceal local edits.
func checkIndexFlags(ctx context.Context, root string, cleanup bool) error {
	files, err := git(ctx, root, "ls-files", "--stage", "-v", "-z")
	if err != nil {
		return err
	}
	for item := range bytes.SplitSeq(files, []byte{0}) {
		if len(item) > 0 && item[0] != 'H' {
			return fmt.Errorf("unsafe Git index entry %q in %s", item, root)
		}
		// A parent repository's status cannot see ignored data inside a
		// populated submodule. Never force-remove that directory.
		if cleanup && bytes.HasPrefix(item, []byte("H 160000 ")) {
			_, path, _ := bytes.Cut(item, []byte{'\t'})
			entries, err := os.ReadDir(filepath.Join(root, string(path)))
			if len(entries) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("inspect nested repository %q before cleanup", path)
			}
		}
	}
	return nil
}

// Git's two-tree checkout can silently overwrite ignored files. Check every
// addition, including paths behind ignored files, symlinks or directories.
func (l Landing) checkPaths(ctx context.Context) error {
	paths, err := gitDiff(ctx, l.Spec, l.Base, l.Commit, "--no-renames", "--raw", "-z")
	if err != nil {
		return err
	}
	for len(paths) != 0 {
		header, rest, ok := bytes.Cut(paths, []byte{0})
		name, tail, valid := bytes.Cut(rest, []byte{0})
		fields := bytes.Fields(header)
		path := string(name)
		top, _, _ := strings.Cut(path, "/")
		if !ok || !valid || len(fields) != 5 || !filepath.IsLocal(path) || strings.EqualFold(top, ".csm") || strings.EqualFold(top, ".git") {
			return fmt.Errorf("unsafe delivery path %q", path)
		}
		if string(fields[0]) == ":160000" || string(fields[1]) == "160000" {
			return fmt.Errorf("integrate nested repository %q manually", path)
		}
		paths = tail
		if string(fields[4]) != "A" {
			continue
		}
		at := l.Spec.RepoRoot
		for part := range strings.SplitSeq(path, "/") {
			at = filepath.Join(at, part)
			info, err := os.Lstat(at)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil || !info.IsDir() || at == filepath.Join(l.Spec.RepoRoot, path) {
				return fmt.Errorf("landing would overwrite existing path %q", at)
			}
		}
	}
	return nil
}

// Apply locks both refs with Git's compare-and-swap transaction, then checks
// the checkout again under the locks. Git releases the transaction on EOF.
// Never reset or force a checkout on error, even after a partial filesystem
// failure, since that could destroy unrelated edits.
func (l Landing) Apply(ctx context.Context) (err error) {
	if err := l.validate(ctx); err != nil {
		return err
	}
	root := l.Spec.RepoRoot
	// A cancellation after checkout must not kill Git before it records the ref.
	finish := context.WithoutCancel(ctx)
	cmd := gitCommand(finish, root, "update-ref", "--no-deref", "--stdin", "-m", "CSM verified fast-forward")
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		in.Close()
		if e := cmd.Wait(); e != nil {
			err = errors.Join(err, fmt.Errorf("Git ref transaction: %w: %s", e, diagnostics.String()))
		}
	}()
	reader := bufio.NewReader(out)
	if _, err := fmt.Fprintf(in, "start\nupdate refs/heads/%s %s %s\nverify refs/heads/%s %s\nprepare\n",
		l.Branch, l.Commit, l.Base, l.Spec.Branch, l.Commit); err != nil {
		return err
	}
	for _, expected := range []string{"start: ok\n", "prepare: ok\n"} {
		if line, err := reader.ReadString('\n'); err != nil || line != expected {
			return errors.New("cannot lock target and delivery refs at the previewed commits")
		}
	}
	if _, err = l.Check(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := git(finish, root, "read-tree", "--no-recurse-submodules", "-m", "-u", l.Base, l.Commit); err != nil {
		return fmt.Errorf("checkout failed; inspect the original project before retrying: %w", err)
	}
	if _, err := git(finish, root, "diff-index", "--cached", "--quiet", l.Commit, "--"); err != nil {
		return fmt.Errorf("checkout changed unexpectedly; inspect the original project: %w", err)
	}
	if _, err := git(finish, root, "diff-files", "--quiet", "--ignore-submodules=none", "--"); err != nil {
		return fmt.Errorf("checkout differs from its index; inspect the original project: %w", err)
	}
	if _, err = io.WriteString(in, "commit\n"); err != nil {
		return fmt.Errorf("inspect the project HEAD, index and worktree: %w", err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "commit: ok\n" {
		return errors.New("could not confirm fast-forward; inspect the project HEAD, index and worktree")
	}
	return nil
}

// CheckAutomaticCleanup includes ignored files that normal status excludes.
func CheckAutomaticCleanup(ctx context.Context, spec WorktreeSpec) error {
	if err := checkIndexFlags(ctx, spec.WorktreePath, true); err != nil {
		return err
	}
	status, err := git(ctx, spec.WorktreePath, "status", "--porcelain=v1", "-z", "--ignored=matching", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("clean up or save local changes and ignored files in %q first", spec.WorktreePath)
	}
	return nil
}
