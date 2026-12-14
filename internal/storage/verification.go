package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/workflow"
)

const verificationReportFile = "report.json"

type VerificationIntegrityError struct{ Err error }

func (e *VerificationIntegrityError) Error() string {
	return "verification integrity: " + e.Err.Error()
}
func (*VerificationIntegrityError) ErrorCode() string { return "verification_integrity_error" }
func (e *VerificationIntegrityError) Unwrap() error   { return e.Err }

func verificationIntegrity(err error) error {
	return &VerificationIntegrityError{Err: err}
}

func verificationSeq(id string) int {
	digits, ok := strings.CutPrefix(id, "verify-")
	seq, err := strconv.Atoi(digits)
	if !ok || err != nil || seq <= 0 || fmt.Sprintf("verify-%03d", seq) != id {
		return 0
	}
	return seq
}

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

func verificationDir(dir, id string) (string, error) {
	if verificationSeq(id) == 0 {
		return "", errors.New("invalid verification report ID")
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err := checkPrivateDir(artifacts); err != nil {
		return "", err
	}
	attempt := filepath.Join(artifacts, id)
	return attempt, checkPrivateDir(attempt)
}

func (s *Store) LoadVerificationReport(runID string, ref workflow.VerificationReportRef) (workflow.VerificationReport, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return workflow.VerificationReport{}, err
	}
	report, err := loadVerificationReport(dir, ref)
	if err != nil {
		return report, verificationIntegrity(err)
	}
	return report, nil
}

func loadVerificationReport(dir string, ref workflow.VerificationReportRef) (workflow.VerificationReport, error) {
	var report workflow.VerificationReport
	artifact, err := verificationDir(dir, ref.VerifyID)
	if err != nil {
		return report, err
	}
	file, err := openRegularFile(filepath.Join(artifact, verificationReportFile))
	if err != nil {
		return report, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return report, err
	}
	if info.Mode().Perm() != 0600 {
		return report, errors.New("verification report must have mode 0600")
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return report, err
	}
	if digest(data) != ref.ReportSHA256 {
		return report, errors.New("verification report SHA-256 mismatch")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return report, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return report, errors.New("unexpected data after verification report")
	}
	if report.VerifyID != ref.VerifyID || report.CheckpointID != ref.CheckpointID || report.VerifiedCommit != ref.VerifiedCommit ||
		report.PlanVersion != ref.PlanVersion || report.CommandSetSHA256 != ref.CommandSetSHA256 {
		return report, errors.New("verification report binding mismatch")
	}
	return report, report.Validate()
}

func (s *Store) ListVerificationReports(runID string) ([]workflow.VerificationReport, error) {
	reports, _, err := s.VerificationReports(runID)
	return reports, err
}

// VerificationReports reads all reports and the latest reference from one metadata snapshot.
func (s *Store) VerificationReports(runID string) ([]workflow.VerificationReport, *workflow.VerificationReportRef, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return nil, nil, err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return nil, nil, err
	}
	reports := make([]workflow.VerificationReport, 0, len(run.VerificationHistory))
	for _, ref := range run.VerificationHistory {
		report, err := loadVerificationReport(dir, ref)
		if err != nil {
			return nil, nil, verificationIntegrity(err)
		}
		reports = append(reports, report)
	}
	return reports, run.LastVerification, nil
}

func validateVerificationMetadata(run RunMetadata) error {
	if run.RoleModes.Verifier != workflow.RoleModeCommand {
		if run.NextVerifySeq != 0 || run.LastVerification != nil || len(run.VerificationHistory) != 0 {
			return errors.New("mock verification cannot have command verification evidence")
		}
		return nil
	}
	if run.NextVerifySeq < 1 {
		return errors.New("invalid verification allocation cursor")
	}
	last := 0
	for _, ref := range run.VerificationHistory {
		seq := verificationSeq(ref.VerifyID)
		if seq <= last || seq >= run.NextVerifySeq || ref.PlanVersion < 1 ||
			len(ref.ReportSHA256) != 64 || len(ref.CommandSetSHA256) != 64 {
			return errors.New("invalid verification report reference")
		}
		last = seq
	}
	if last == 0 && run.LastVerification != nil ||
		last != 0 && (run.LastVerification == nil || *run.LastVerification != run.VerificationHistory[len(run.VerificationHistory)-1]) {
		return errors.New("latest verification reference disagrees with verification history")
	}
	return nil
}

func validateLastVerification(dir string, run RunMetadata) error {
	var report workflow.VerificationReport
	if run.LastVerification != nil {
		var err error
		report, err = loadVerificationReport(dir, *run.LastVerification)
		if err != nil {
			return verificationIntegrity(err)
		}
	}
	// The workflow snapshot can lag independently published reports while running.
	if run.Status == workflow.StatusRunning {
		return nil
	}
	if run.RoleModes.Verifier != workflow.RoleModeCommand {
		if run.Delivery != nil && (run.Delivery.CodeVerified || run.Delivery.GitCommitBound || run.Delivery.VerifiedCommit != "") {
			return verificationIntegrity(errors.New("mock delivery claims command verification"))
		}
		return nil
	}
	checkOutput := func(result *workflow.VerifierOutput) error {
		if result == nil || result.Report == nil || run.LastVerification == nil ||
			result.ReportSHA256 != run.LastVerification.ReportSHA256 || result.Passed != report.Passed ||
			result.Simulated || result.PlanVersion != report.PlanVersion || !reflect.DeepEqual(*result.Report, report) {
			return verificationIntegrity(errors.New("graph verification evidence disagrees with the latest report"))
		}
		return nil
	}
	if run.StateSnapshot.VerifyResult != nil {
		if err := checkOutput(run.StateSnapshot.VerifyResult); err != nil {
			return err
		}
	}
	if pending := run.PendingInterrupt; pending != nil && pending.Kind == workflow.InterruptReviewRequired {
		if pending.ReviewerInput == nil || !report.Passed || report.PlanVersion != pending.PlanVersion ||
			(report.GitCommitBound && (report.CheckpointID != run.LastCodeCheckpointID || report.VerifiedCommit != run.ExpectedWorktreeHEAD)) {
			return verificationIntegrity(errors.New("review pause is missing verification for the current plan and checkpoint"))
		}
		if err := checkOutput(&pending.ReviewerInput.VerifyResult); err != nil {
			return err
		}
	}
	if run.Status == workflow.StatusCompleted {
		delivery := run.Delivery
		if run.LastVerification == nil || !report.Passed || delivery == nil || !delivery.CodeVerified ||
			delivery.VerificationMode != workflow.RoleModeCommand || delivery.VerificationReportID != report.VerifyID ||
			delivery.VerificationReportSHA256 != run.LastVerification.ReportSHA256 ||
			delivery.GitCommitBound != report.GitCommitBound || delivery.VerifiedCommit != report.VerifiedCommit ||
			(report.GitCommitBound && (delivery.FinalCommit != report.VerifiedCommit || report.VerifiedCommit != run.ExpectedWorktreeHEAD ||
				report.CheckpointID != run.LastCodeCheckpointID)) {
			return verificationIntegrity(errors.New("completed delivery disagrees with verification evidence"))
		}
	}
	return nil
}

func writeReport(dir string, report workflow.VerificationReport) (workflow.VerificationReportRef, error) {
	var ref workflow.VerificationReportRef
	artifact, err := verificationDir(dir, report.VerifyID)
	if err != nil {
		return ref, err
	}
	if _, err := os.Lstat(filepath.Join(artifact, verificationReportFile)); !errors.Is(err, os.ErrNotExist) {
		return ref, errors.New("verification report destination already exists or cannot be inspected")
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return ref, err
	}
	data = append(data, '\n')
	if err := writeAtomic(artifact, verificationReportFile, data); err != nil {
		return ref, err
	}
	ref = workflow.VerificationReportRef{
		VerifyID: report.VerifyID, CheckpointID: report.CheckpointID, VerifiedCommit: report.VerifiedCommit,
		PlanVersion: report.PlanVersion, CommandSetSHA256: report.CommandSetSHA256, ReportSHA256: digest(data),
	}
	return ref, nil
}
