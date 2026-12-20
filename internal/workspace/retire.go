package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// Retirement is a local, compare-and-swap deletion of recorded, merged pins.
// A checkpoint rolled back before delivery might not be in the target history.
type Retirement struct {
	Repo   string            `json:"repository"`
	Target string            `json:"target"`
	Head   string            `json:"target_head"`
	Refs   map[string]string `json:"refs"`
}
type RetiredTree struct {
	Spec        WorktreeSpec
	Head        string
	Checkpoints []CheckpointRef
}

func PreviewRetirement(ctx context.Context, root, branch, final string, trees []RetiredTree) (*Retirement, error) {
	if !isCanonicalDir(root) || branch == "" || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "csm/") || !commitPattern.MatchString(final) {
		return nil, errors.New("invalid delivery or target")
	}
	target := "refs/heads/" + branch
	if _, err := git(ctx, root, "check-ref-format", target); err != nil {
		return nil, err
	}
	common, err := commonGitDir(ctx, root)
	if err != nil || requireAbsent(filepath.Join(common, "info", "grafts")) != nil {
		return nil, errors.New("cannot establish unmodified Git history")
	}
	head, err := gitLine(ctx, root, "show-ref", "--verify", "--hash", target)
	if err != nil || !commitPattern.MatchString(head) {
		return nil, errors.New("missing local target")
	}
	if _, err := git(ctx, root, "--no-replace-objects", "merge-base", "--is-ancestor", final, head); err != nil {
		return nil, errors.New("delivery is not in the named branch")
	}
	expected := map[string]string{}
	for _, tree := range trees {
		spec := tree.Spec
		if spec.RepoRoot != root || !runIDPattern.MatchString(spec.RunID) || spec.Branch != "csm/"+spec.RunID ||
			filepath.Dir(spec.WorktreeGitDir) != filepath.Join(common, "worktrees") || requireAbsent(spec.WorktreeGitDir) != nil ||
			spec.WorktreePath != filepath.Join(spec.RunDir, "worktree") || requireAbsent(spec.WorktreePath) != nil {
			return nil, errors.New("worktree still present or identity mismatch")
		}
		expected["refs/heads/"+spec.Branch] = tree.Head
		for _, cp := range tree.Checkpoints {
			name, err := CheckpointRefName(spec.RunID, cp.ID)
			if err != nil || cp.Ref != name {
				return nil, errors.New("invalid recorded checkpoint")
			}
			expected[name] = cp.CommitSHA
		}
	}
	// Read only merged refs. Keep unknown pins, changed tips, symbolic refs
	// and checked-out branches, even if they share a managed prefix.
	refs, err := gitLine(ctx, root, "--no-replace-objects", "for-each-ref", "--merged="+head, "--format=%(refname)%00%(objectname)%00%(symref)%00%(worktreepath)", "refs/heads/csm/", "refs/csm/", target)
	if err != nil {
		return nil, err
	}
	p := &Retirement{Repo: root, Target: target, Head: head, Refs: map[string]string{}}
	found := false
	for line := range strings.SplitSeq(refs, "\n") {
		parts := strings.Split(line, "\x00")
		if len(parts) != 4 {
			return nil, errors.New("unexpected Git ref")
		}
		ref, sha := parts[0], parts[1]
		if ref == target && sha == head && parts[2] == "" {
			found = true
		}
		if expected[ref] == sha && commitPattern.MatchString(sha) && parts[2] == "" && parts[3] == "" {
			p.Refs[ref] = sha
		}
	}
	if !found {
		return nil, errors.New("target changed or symbolic")
	}
	return p, nil
}

// Apply verifies the destination and deletes the previewed refs together.
// No Git object pruning, reflog expiry, remote update or forced checkout.
func (p *Retirement) Apply(ctx context.Context) error {
	if len(p.Refs) == 0 {
		return nil
	}
	var input strings.Builder
	fmt.Fprintf(&input, "start\nverify %s %s\n", p.Target, p.Head)
	names := make([]string, 0, len(p.Refs))
	for ref := range p.Refs {
		names = append(names, ref)
	}
	slices.Sort(names)
	for _, ref := range names {
		fmt.Fprintf(&input, "delete %s %s\n", ref, p.Refs[ref])
	}
	input.WriteString("prepare\ncommit\n")
	cmd := gitCommand(ctx, p.Repo, "update-ref", "--no-deref", "--stdin")
	cmd.Stdin = strings.NewReader(input.String())
	_, err := runGit(cmd, "retire merged refs")
	return err
}
