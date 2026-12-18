package storage

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// Legacy writers exist only in storage tests to construct and damage historical fixtures.
// AllocateVerificationDir reserves an attempt while the caller holds the run lock.
func (s *Store) AllocateVerificationDir(runID string) (string, string, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return "", "", err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return "", "", verificationIntegrity(err)
	}
	if err := validateLastVerification(dir, run); err != nil {
		return "", "", err
	}
	if run.Status != workflow.StatusRunning || run.RoleModes.Verifier != workflow.RoleModeCommand ||
		run.NextVerifySeq < 1 || run.NextVerifySeq == math.MaxInt {
		return "", "", verificationIntegrity(errors.New("verification allocation requires a running command verifier"))
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err := ensurePrivateDir(artifacts); err != nil {
		return "", "", err
	}
	id := fmt.Sprintf("verify-%03d", run.NextVerifySeq)
	artifact := filepath.Join(artifacts, id)
	if err := os.Mkdir(artifact, 0700); err != nil {
		return "", "", err
	}
	if err := syncDirectory(artifacts); err != nil {
		return "", "", err
	}
	run.NextVerifySeq++
	if err := writeMetadataUpdate(dir, run); err != nil {
		return "", "", err
	}
	return id, artifact, nil
}

// CommitVerificationReport publishes evidence while the caller holds the run lock.
func (s *Store) CommitVerificationReport(runID string, report workflow.VerificationReport) (workflow.VerificationReportRef, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	ref, err := s.commitVerificationReport(runID, report)
	if err != nil {
		return ref, verificationIntegrity(err)
	}
	return ref, nil
}

func (s *Store) commitVerificationReport(runID string, report workflow.VerificationReport) (workflow.VerificationReportRef, error) {
	var ref workflow.VerificationReportRef
	if err := report.Validate(); err != nil {
		return ref, err
	}
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return ref, err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return ref, err
	}
	if err := validateLastVerification(dir, run); err != nil {
		return ref, err
	}
	seq := verificationSeq(report.VerifyID)
	if run.Status != workflow.StatusRunning || run.RoleModes.Verifier != workflow.RoleModeCommand ||
		seq == 0 || seq != run.NextVerifySeq-1 ||
		(run.LastVerification != nil && verificationSeq(run.LastVerification.VerifyID) >= seq) ||
		report.GitCommitBound != (run.WorkspaceSpec.Mode == workflow.WorkspaceModeWorktree) ||
		report.CheckpointID != run.LastCodeCheckpointID || report.VerifiedCommit != run.ExpectedWorktreeHEAD {
		return ref, errors.New("verification report does not match the allocated attempt or active checkpoint")
	}
	ref, err = writeReport(dir, report)
	if err != nil {
		return ref, err
	}
	run.VerificationHistory = append(run.VerificationHistory, ref)
	run.LastVerification = &ref
	if err := writeMetadataUpdate(dir, run); err != nil {
		return workflow.VerificationReportRef{}, err
	}
	return ref, nil
}
