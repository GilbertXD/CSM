package orchestration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

type VerifiedProvenance struct {
	Revision       int                              `json:"plan_revision"`
	VerifierTask   string                           `json:"verifier_task"`
	VerifiedCommit string                           `json:"verified_commit"`
	Reports        []workflow.VerificationReportRef `json:"reports,omitempty"`
}

type BuilderOrigin struct {
	Source        int                 `json:"source"`
	Base          string              `json:"base"`
	Commit        string              `json:"commit"`
	Checkpoint    string              `json:"checkpoint,omitempty"`
	Artifacts     map[string]string   `json:"artifacts,omitempty"`
	Revision      int                 `json:"plan_revision"`
	StaticKey     string              `json:"static_sha256"`
	VerifiedChain *VerifiedProvenance `json:"verified_chain,omitempty"`
}

type RetentionRecord struct {
	ID                   int                              `json:"retention_id"`
	Task                 string                           `json:"task_id"`
	Generation           int                              `json:"generation"`
	Revision             int                              `json:"plan_revision"`
	Strategy             string                           `json:"strategy"`
	Reason               string                           `json:"reason"`
	Disposition          string                           `json:"disposition"`
	OriginSource         int                              `json:"origin_source"`
	OriginBase           string                           `json:"origin_base,omitempty"`
	OriginCommit         string                           `json:"origin_commit,omitempty"`
	OriginCheckpoint     string                           `json:"origin_checkpoint,omitempty"`
	OriginVerifiedCommit string                           `json:"origin_verified_commit,omitempty"`
	OriginReports        []workflow.VerificationReportRef `json:"origin_reports,omitempty"`
	NewBase              string                           `json:"new_base,omitempty"`
	CandidateSource      int                              `json:"candidate_source"`
	CandidateCommit      string                           `json:"candidate_commit,omitempty"`
	CandidateCheckpoint  string                           `json:"candidate_checkpoint,omitempty"`
	CandidateKey         string                           `json:"candidate_key,omitempty"`
	ChangedInputs        []string                         `json:"changed_inputs,omitempty"`
	InputDigests         map[string]string                `json:"input_digests,omitempty"`
	OutputDigests        map[string]string                `json:"output_digests,omitempty"`
	RequiredChecks       []string                         `json:"required_checks,omitempty"`
	VerifiedCommit       string                           `json:"verified_commit,omitempty"`
	Reports              []workflow.VerificationReportRef `json:"reports,omitempty"`
	RepairAttemptID      int                              `json:"repair_attempt_id,omitempty"`
	CreatedAt            time.Time                        `json:"created_at"`
	UpdatedAt            time.Time                        `json:"updated_at,omitzero"`
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	cleanA := strings.TrimSuffix(a, "/")
	cleanB := strings.TrimSuffix(b, "/")
	if cleanA == cleanB {
		return true
	}
	if strings.HasSuffix(a, "/") && strings.HasPrefix(cleanB, a) {
		return true
	}
	if strings.HasSuffix(b, "/") && strings.HasPrefix(cleanA, b) {
		return true
	}
	return false
}

func hasInputOutputOverlap(inputs, outputs []string) bool {
	for _, in := range inputs {
		for _, out := range outputs {
			if pathsOverlap(in, out) {
				return true
			}
		}
	}
	return false
}

func (r *Run) builderStaticKey(t workflow.PlanTask) string {
	return Fingerprint([]any{t, r.Record.Bindings[t.ID], r.Record.Base, r.Record.Plan.Verification, r.Record.Config})
}

func candidateFailureKey(taskID, key, newBase, originBase, originCommit string) string {
	return Fingerprint([]string{taskID, key, newBase, originBase, originCommit})
}

func activeCheckpointID(tree TaskTree) string {
	if len(tree.Active) == 0 {
		return ""
	}
	return tree.Active[len(tree.Active)-1]
}

func (r *Run) findRetention(id int) *RetentionRecord {
	if id <= 0 || id > len(r.Record.Retentions) {
		return nil
	}
	if r.Record.Retentions[id-1].ID == id {
		return &r.Record.Retentions[id-1]
	}
	for i := range r.Record.Retentions {
		if r.Record.Retentions[i].ID == id {
			return &r.Record.Retentions[i]
		}
	}
	return nil
}

func (r *Run) appendRetention(rec RetentionRecord) *RetentionRecord {
	now := time.Now().UTC()
	rec.ID = len(r.Record.Retentions) + 1
	rec.CreatedAt = now
	rec.UpdatedAt = now
	r.Record.Retentions = append(r.Record.Retentions, rec)
	return &r.Record.Retentions[len(r.Record.Retentions)-1]
}

func (r *Run) RevokePendingRetention(taskID, reason string) {
	now := time.Now().UTC()
	for i := range r.Record.Retentions {
		rec := &r.Record.Retentions[i]
		if rec.Task == taskID && (rec.Disposition == "pending_revalidation" || rec.Disposition == "replaying") {
			rec.Disposition = "revoked"
			rec.Reason = reason
			rec.UpdatedAt = now
		}
	}
}

func (r *Run) markFailedCandidate(taskID, reason, verifiedCommit string, reports []workflow.VerificationReportRef, disposition string) {
	s := &r.Record
	res, ok := s.Results[taskID]
	if !ok || !res.PendingRevalidation || res.RetentionID <= 0 {
		return
	}
	rec := r.findRetention(res.RetentionID)
	if rec == nil {
		return
	}
	if s.FailedRetentions == nil {
		s.FailedRetentions = map[string]bool{}
	}
	s.FailedRetentions[candidateFailureKey(taskID, rec.CandidateKey, rec.NewBase, rec.OriginBase, rec.OriginCommit)] = true
	rec.Disposition = disposition
	rec.Reason = reason
	rec.VerifiedCommit = verifiedCommit
	rec.Reports = slices.Clone(reports)
	rec.UpdatedAt = time.Now().UTC()
}

func (r *Run) commandDigestByID(id string) (string, bool, error) {
	for _, cmd := range r.Record.Config.Commands {
		if cmd.ID != id {
			continue
		}
		_, digest, err := verifier.MergeCommands([]workflow.VerifyCommandSpec{cmd}, nil)
		return digest, true, err
	}
	return "", false, nil
}

func (r *Run) ReportsCoverChecks(ctx context.Context, reports []workflow.VerificationReportRef, checkIDs []string, commit string) (bool, error) {
	if err := verifier.CheckInputs(r.Record.Config.Commands); err != nil {
		return false, err
	}
	for _, cid := range checkIDs {
		digest, found, err := r.commandDigestByID(cid)
		if err != nil || !found {
			return false, err
		}
		matched := false
		for _, ref := range reports {
			if ref.CommandSetSHA256 != digest || ref.VerifiedCommit != commit {
				continue
			}
			report, err := r.Store.LoadVerificationReport(r.Record.ID, ref)
			if err != nil {
				return false, err
			}
			if report.Passed && report.GitCommitBound && report.VerifiedCommit == commit && report.Integrity.AfterChecked {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	_ = ctx
	return true, nil
}

func (r *Run) collectVerifiedReportsOnCommit(commit string) []workflow.VerificationReportRef {
	var out []workflow.VerificationReportRef
	seen := map[string]bool{}
	for _, t := range r.Record.Plan.Tasks {
		if t.Role != "verifier" {
			continue
		}
		res, ok := r.Record.Results[t.ID]
		if !ok || res.Commit != commit {
			continue
		}
		for _, ref := range res.Reports {
			if ref.VerifiedCommit == commit && !seen[ref.VerifyID] {
				seen[ref.VerifyID] = true
				out = append(out, ref)
			}
		}
	}
	return out
}

func (r *Run) recordVerifiedOrigins(ctx context.Context, verifierTask workflow.PlanTask, verifiedCommit string, verifierReports []workflow.VerificationReportRef) error {
	s := &r.Record
	if s.Origins == nil {
		s.Origins = map[string]BuilderOrigin{}
	}
	// Combine reports from this verifier and any sibling verifiers on the same commit.
	allReports := slices.Clone(verifierReports)
	seen := map[string]bool{}
	for _, ref := range allReports {
		seen[ref.VerifyID] = true
	}
	for _, ref := range r.collectVerifiedReportsOnCommit(verifiedCommit) {
		if !seen[ref.VerifyID] {
			seen[ref.VerifyID] = true
			allReports = append(allReports, ref)
		}
	}
	vSource := r.DAG.Source[verifierTask.ID]
	vSrcRes, ok := s.Results[vSource]
	if !ok || vSrcRes.Source < 0 || vSrcRes.Source >= len(s.Trees) {
		return errors.New("missing verifier source tree")
	}
	vTree := s.Trees[vSrcRes.Source]

	// Confirm any pending candidates whose required checks are now all verified on verifiedCommit.
	for _, task := range s.Plan.Tasks {
		if task.Role != "builder" || len(task.RevalidateWith) == 0 {
			continue
		}
		if r.DAG.RevalidateSource[task.ID] != vSource {
			continue
		}
		bRes, ok := s.Results[task.ID]
		if !ok || !bRes.PendingRevalidation {
			continue
		}
		covered, err := r.ReportsCoverChecks(ctx, allReports, task.RevalidateWith, verifiedCommit)
		if err != nil {
			return err
		}
		if !covered {
			continue
		}
		isAnc, err := workspace.IsAncestor(ctx, vTree.Spec, bRes.Commit, verifiedCommit)
		if err != nil {
			return err
		}
		if !isAnc {
			return fmt.Errorf("candidate %s commit %s is not included in verified commit %s", task.ID, bRes.Commit, verifiedCommit)
		}
		bRes.PendingRevalidation = false
		s.Results[task.ID] = bRes
		if n := s.Nodes[task.ID]; n != nil {
			n.State = "completed"
			n.Disposition = "confirmed"
		}
		if rec := r.findRetention(bRes.RetentionID); rec != nil {
			rec.Disposition = "confirmed"
			rec.VerifiedCommit = verifiedCommit
			rec.Reports = slices.Clone(allReports)
			rec.UpdatedAt = time.Now().UTC()
		}
		s.Events = append(s.Events, "confirm candidate "+task.ID+" "+bRes.Commit+" on "+verifiedCommit)
	}

	// Record verified origin provenance for all ancestor builders declaring revalidate_with.
	for _, task := range s.Plan.Tasks {
		if task.Role != "builder" || len(task.RevalidateWith) == 0 {
			continue
		}
		if !r.DAG.Ancestors[verifierTask.ID][task.ID] || r.DAG.RevalidateSource[task.ID] != vSource {
			continue
		}
		bRes, ok := s.Results[task.ID]
		if !ok || bRes.PendingRevalidation || bRes.Source < 0 || bRes.Source >= len(s.Trees) {
			continue
		}
		covered, err := r.ReportsCoverChecks(ctx, allReports, task.RevalidateWith, verifiedCommit)
		if err != nil {
			return err
		}
		if !covered {
			continue
		}
		bTree := s.Trees[bRes.Source]
		isAnc, err := workspace.IsAncestor(ctx, bTree.Spec, bRes.Commit, verifiedCommit)
		if err != nil {
			return err
		}
		if !isAnc {
			continue
		}
		s.Origins[task.ID] = BuilderOrigin{
			Source:     bRes.Source,
			Base:       bTree.Base,
			Commit:     bRes.Commit,
			Checkpoint: activeCheckpointID(bTree),
			Artifacts:  maps.Clone(bRes.Artifacts),
			Revision:   s.Revision,
			StaticKey:  r.builderStaticKey(task),
			VerifiedChain: &VerifiedProvenance{
				Revision:       s.Revision,
				VerifierTask:   verifierTask.ID,
				VerifiedCommit: verifiedCommit,
				Reports:        slices.Clone(allReports),
			},
		}
	}
	return nil
}

func (r *Run) tryRetainCandidate(ctx context.Context, t workflow.PlanTask, newBase, key string, inputVersions map[string]string, generation int) (retained bool, paused bool, fallbackReason string, err error) {
	s := &r.Record
	if len(t.RevalidateWith) == 0 {
		return false, false, "", nil
	}
	if len(t.Inputs) == 0 || len(t.Outputs) == 0 {
		return false, false, "missing_declared_scope", nil
	}
	if hasInputOutputOverlap(t.Inputs, t.Outputs) {
		return false, false, "input_output_overlap", nil
	}
	origin, ok := s.Origins[t.ID]
	if !ok || origin.VerifiedChain == nil || len(origin.VerifiedChain.Reports) == 0 {
		return false, false, "no_verified_chain", nil
	}
	if origin.Revision != s.Revision || origin.VerifiedChain.Revision != s.Revision {
		return false, false, "plan_revision_changed", nil
	}
	if origin.StaticKey != r.builderStaticKey(t) {
		return false, false, "binding_or_task_changed", nil
	}
	if origin.Base == newBase {
		return false, false, "same_baseline_config_changed", nil
	}
	failKey := candidateFailureKey(t.ID, key, newBase, origin.Base, origin.Commit)
	if s.FailedRetentions[failKey] {
		return false, false, "previously_failed_candidate", nil
	}

	// Verify integrity of the original checkpoint, refs, worktree, and verified reports.
	// Integrity failures block the run instead of silently rebuilding to mask corruption.
	if origin.Source < 0 || origin.Source >= len(s.Trees) {
		return false, false, "", errors.New("missing origin candidate worktree")
	}
	originTree := s.Trees[origin.Source]
	if originTree.Head != origin.Commit || originTree.Cleaned {
		return false, false, "", errors.New("stale or cleaned origin candidate checkpoint")
	}
	if err := workspace.VerifyCheckpointRefs(ctx, originTree.Spec, originTree.Refs); err != nil {
		return false, false, "", err
	}
	if err := workspace.VerifyExclusiveState(ctx, originTree.Spec, origin.Commit, true); err != nil {
		return false, false, "", err
	}
	for _, ref := range origin.VerifiedChain.Reports {
		report, err := r.Store.LoadVerificationReport(s.ID, ref)
		if err != nil {
			return false, false, "", fmt.Errorf("origin verification report invalid: %w", err)
		}
		if !report.Passed || !report.GitCommitBound || report.VerifiedCommit != origin.VerifiedChain.VerifiedCommit || !report.Integrity.AfterChecked {
			return false, false, "", errors.New("origin verification report is not commit-bound and passing")
		}
	}
	covered, err := r.ReportsCoverChecks(ctx, origin.VerifiedChain.Reports, t.RevalidateWith, origin.VerifiedChain.VerifiedCommit)
	if err != nil {
		return false, false, "", err
	}
	if !covered {
		return false, false, "verification_spec_changed", nil
	}
	isAnc, err := workspace.IsAncestor(ctx, originTree.Spec, origin.Commit, origin.VerifiedChain.VerifiedCommit)
	if err != nil {
		return false, false, "", err
	}
	if !isAnc {
		return false, false, "", errors.New("origin commit is not part of its recorded verified commit")
	}
	originPaths, err := workspace.ChangedPaths(ctx, originTree.Spec, origin.Base, origin.Commit)
	if err != nil {
		return false, false, "", err
	}
	for _, p := range originPaths {
		if !matchesPath(p, t.Outputs) {
			return false, false, "", fmt.Errorf("origin change outside declared outputs: %s", p)
		}
	}
	originVersions, err := workspace.ArtifactVersions(ctx, originTree.Spec, origin.Commit, t.Outputs)
	if err != nil {
		return false, false, "", err
	}
	if Fingerprint(originVersions) != Fingerprint(origin.Artifacts) {
		return false, false, "", errors.New("origin artifact version mismatch")
	}
	originEntries, err := workspace.ArtifactEntries(ctx, originTree.Spec, origin.Commit, t.Outputs)
	if err != nil {
		return false, false, "", err
	}

	// Inspect upstream diff from origin.Base to newBase.
	changed, err := workspace.ChangedPaths(ctx, originTree.Spec, origin.Base, newBase)
	if err != nil {
		return false, false, "", err
	}
	if len(changed) == 0 {
		return false, false, "no_upstream_change", nil
	}
	for _, path := range changed {
		if matchesPath(path, s.Plan.Verification.GlobalPaths) {
			return false, false, "global_path_changed", nil
		}
		if matchesPath(path, t.Outputs) {
			return false, false, "output_path_changed_upstream", nil
		}
		if !matchesPath(path, t.Inputs) {
			return false, false, "unmapped_upstream_change", nil
		}
	}

	// Revoke any superseded pending candidate for this task before recording the new intent.
	r.RevokePendingRetention(t.ID, "upstream_changed")

	// Persist intent before creating or mutating any worktree.
	rec := r.appendRetention(RetentionRecord{
		Task:                 t.ID,
		Generation:           generation,
		Revision:             s.Revision,
		Strategy:             "candidate_retained",
		Reason:               "declared_inputs_changed",
		Disposition:          "replaying",
		OriginSource:         origin.Source,
		OriginBase:           origin.Base,
		OriginCommit:         origin.Commit,
		OriginCheckpoint:     origin.Checkpoint,
		OriginVerifiedCommit: origin.VerifiedChain.VerifiedCommit,
		OriginReports:        slices.Clone(origin.VerifiedChain.Reports),
		NewBase:              newBase,
		CandidateSource:      -1,
		CandidateKey:         key,
		ChangedInputs:        changed,
		InputDigests:         maps.Clone(inputVersions),
		RequiredChecks:       slices.Clone(t.RevalidateWith),
	})
	recID := rec.ID
	s.InFlight = fmt.Sprintf("retain %s %d", t.ID, recID)
	if err := r.Save(); err != nil {
		return false, false, "", err
	}

	idx, err := r.checkout(ctx, t.ID, newBase)
	if err != nil {
		s.InFlight = ""
		if cur := r.findRetention(recID); cur != nil {
			cur.Disposition = "failed_replay"
			cur.Reason = "checkout_failed"
			cur.UpdatedAt = time.Now().UTC()
		}
		_ = r.Save()
		return false, false, "", err
	}
	if cur := r.findRetention(recID); cur != nil {
		cur.CandidateSource = idx
		cur.UpdatedAt = time.Now().UTC()
	}
	if err := r.Save(); err != nil {
		return false, false, "", err
	}

	tree := &s.Trees[idx]
	candidateHead, err := workspace.ReplayDeltaWithMessage(ctx, tree.Spec, newBase, origin.Base, origin.Commit, "CSM retain candidate delta pending revalidation: "+t.ID)
	if errors.Is(err, workspace.ErrMergeConflict) {
		s.InFlight = ""
		if cur := r.findRetention(recID); cur != nil {
			cur.Disposition = "conflict"
			cur.Reason = "merge_conflict"
			cur.UpdatedAt = time.Now().UTC()
		}
		r.Pause("merge_conflict", t.ID, err.Error(), newBase)
		return false, true, "", r.Save()
	}
	if err != nil {
		s.InFlight = ""
		if cur := r.findRetention(recID); cur != nil {
			cur.Disposition = "failed_replay"
			cur.Reason = "replay_error"
			cur.UpdatedAt = time.Now().UTC()
		}
		_ = r.Save()
		return false, false, "", err
	}

	replayedPaths, err := workspace.ChangedPaths(ctx, tree.Spec, newBase, candidateHead)
	if err != nil {
		s.InFlight = ""
		_ = r.Save()
		return false, false, "", err
	}
	pathsValid := slices.Equal(replayedPaths, originPaths)
	for _, p := range replayedPaths {
		if !matchesPath(p, t.Outputs) {
			pathsValid = false
			break
		}
	}
	replayedVersions, err := workspace.ArtifactVersions(ctx, tree.Spec, candidateHead, t.Outputs)
	if err != nil {
		s.InFlight = ""
		_ = r.Save()
		return false, false, "", err
	}
	replayedEntries, err := workspace.ArtifactEntries(ctx, tree.Spec, candidateHead, t.Outputs)
	if err != nil {
		s.InFlight = ""
		_ = r.Save()
		return false, false, "", err
	}
	if !pathsValid || Fingerprint(replayedVersions) != Fingerprint(origin.Artifacts) || Fingerprint(replayedEntries) != Fingerprint(originEntries) {
		s.InFlight = ""
		if cur := r.findRetention(recID); cur != nil {
			cur.Disposition = "drift_blocked"
			cur.Reason = "output_drift"
			cur.CandidateCommit = candidateHead
			cur.UpdatedAt = time.Now().UTC()
		}
		_ = r.Save()
		return false, false, "", errors.New("retained candidate output drift detected")
	}

	tree.Head = candidateHead
	if err := tree.pin(ctx); err != nil {
		s.InFlight = ""
		_ = r.Save()
		return false, false, "", err
	}
	delete(s.Sessions, t.ID)
	cpID := activeCheckpointID(*tree)
	s.Results[t.ID] = TaskResult{
		Source:              idx,
		Commit:              tree.Head,
		Key:                 key,
		Artifacts:           replayedVersions,
		PendingRevalidation: true,
		RetentionID:         recID,
	}
	if cur := r.findRetention(recID); cur != nil {
		cur.Disposition = "pending_revalidation"
		cur.CandidateSource = idx
		cur.CandidateCommit = tree.Head
		cur.CandidateCheckpoint = cpID
		cur.OutputDigests = maps.Clone(replayedVersions)
		cur.UpdatedAt = time.Now().UTC()
	}
	s.InFlight = ""
	if n := s.Nodes[t.ID]; n != nil {
		n.Disposition = "pending_revalidation"
		n.RetentionID = recID
	}
	s.Events = append(s.Events, "retain candidate "+t.ID+" "+origin.Commit+" -> "+tree.Head+" on "+newBase)
	return true, false, "", r.Save()
}

func (r *Run) recordFallbackRebuild(t workflow.PlanTask, base, key, reason string, generation int) int {
	s := &r.Record
	origin := s.Origins[t.ID]
	originSource := -1
	if _, ok := s.Origins[t.ID]; ok {
		originSource = origin.Source
	} else if old, exists := s.Results[t.ID]; exists {
		originSource = old.Source
		origin.Commit = old.Commit
		if old.Source >= 0 && old.Source < len(s.Trees) {
			origin.Base = s.Trees[old.Source].Base
			origin.Checkpoint = activeCheckpointID(s.Trees[old.Source])
		}
	}
	rec := r.appendRetention(RetentionRecord{
		Task:             t.ID,
		Generation:       generation,
		Revision:         s.Revision,
		Strategy:         "rebuild",
		Reason:           reason,
		Disposition:      "rebuilt",
		OriginSource:     originSource,
		OriginBase:       origin.Base,
		OriginCommit:     origin.Commit,
		OriginCheckpoint: origin.Checkpoint,
		NewBase:          base,
		CandidateSource:  -1,
		CandidateKey:     key,
		RequiredChecks:   slices.Clone(t.RevalidateWith),
	})
	if n := s.Nodes[t.ID]; n != nil {
		n.Disposition = "rebuilt"
		n.RetentionID = rec.ID
	}
	s.Events = append(s.Events, "rebuild "+t.ID+" reason="+reason)
	return rec.ID
}

// recoverToPause verifies Git refs, worktrees, results, and in-flight operations
// before deciding whether an abandoned run can safely resume or must block with
// uncertain_effects.
func (r *Run) RecoverToPause(ctx context.Context) error {
	s := &r.Record
	uncertain := func(reason string) error {
		r.Pause("uncertain_effects", "", reason, "")
		return r.Save()
	}
	if strings.HasPrefix(s.InFlight, "resolve ") {
		if err := r.finishResolution(ctx); err != nil {
			return fmt.Errorf("incomplete host decision, preserve the scene: %w", err)
		}
		return nil
	}
	if a := s.Unresolved(); a != nil {
		r.Pause("uncertain_effects", a.Task, "execution cannot be safely replayed; inspect with runs recover", a.Base)
		return r.Save()
	}
	for i := range s.Trees {
		tree := s.Trees[i]
		if tree.Cleaned {
			continue
		}
		if err := workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err != nil {
			return uncertain(fmt.Sprintf("worktree %s checkpoint refs invalid: %v", tree.Task, err))
		}
		pending := s.Pending[tree.BoundTask]
		if pending.Recovery > 0 && pending.Scene != "" && pending.Recovery <= len(s.Attempts) && s.Attempts[pending.Recovery-1].Tree == tree.Spec.RunID {
			if err := r.checkRecoveryInput(ctx, tree.BoundTask, pending); err != nil {
				return uncertain(err.Error())
			}
			continue
		}
		if err := workspace.VerifyExclusiveState(ctx, tree.Spec, tree.Head, true); err != nil {
			return uncertain(fmt.Sprintf("worktree %s has unconfirmed git changes: %v", tree.Task, err))
		}
	}
	for id, res := range s.Results {
		if slices.Contains(s.Invalidated, id) {
			continue
		}
		if err := r.Confirm(ctx, res); err != nil {
			return uncertain(fmt.Sprintf("result %s failed integrity check: %v", id, err))
		}
	}
	if s.InFlight != "" {
		if fields := strings.Fields(s.InFlight); len(fields) == 3 && fields[0] == "retain" {
			taskID := fields[1]
			recID, err := strconv.Atoi(fields[2])
			rec := r.findRetention(recID)
			if err == nil && rec != nil && rec.Task == taskID && rec.Disposition == "replaying" && rec.CandidateSource < 0 && rec.CandidateCommit == "" {
				gen := 0
				for _, tree := range s.Trees {
					if tree.Task == taskID {
						gen++
					}
				}
				nextDir := filepath.Join(r.Dir, "trees", r.BranchID(taskID, gen))
				if _, statErr := os.Lstat(nextDir); os.IsNotExist(statErr) {
					rec.Disposition = "revoked"
					rec.Reason = "recovered_before_replay"
					rec.UpdatedAt = time.Now().UTC()
					s.InFlight = ""
					r.Pause("recovered", "", "pre-replay intent had no side effects; confirmed tasks will be reused", "")
					return r.Save()
				}
			}
		}
		return uncertain("unconfirmed operation (" + s.InFlight + "); inspect receipts and worktrees before aborting")
	}
	r.Pause("recovered", "", "confirmed tasks will be reused", "")
	return r.Save()
}
