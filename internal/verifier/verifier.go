// Package verifier runs trusted, structured verification commands without an LLM.
package verifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/process"
)

const (
	DefaultTimeoutMs = 120000
	maxRawLog        = 8 << 20
	maxOutputLine    = 1 << 20
	maxExcerpt       = 2048
)

type TestStats struct {
	Executed        int      `json:"executed"`
	Passed          int      `json:"passed"`
	Failed          int      `json:"failed"`
	Skipped         int      `json:"skipped"`
	SkippedNames    []string `json:"skipped_names,omitempty"`
	PackagesNoTests []string `json:"packages_no_tests,omitempty"`
}

type CommandResult struct {
	ID              string      `json:"id"`
	Argv            []string    `json:"argv"`
	EffectiveArgv   []string    `json:"effective_argv"`
	ExitCode        int         `json:"exit_code"`
	TimedOut        bool        `json:"timed_out"`
	DurationMs      int64       `json:"duration_ms"`
	TestStats       TestStats   `json:"test_stats"`
	FailureKind     FailureKind `json:"failure_kind,omitempty"`
	FailureExcerpt  string      `json:"failure_excerpt,omitempty"`
	StdoutLog       string      `json:"stdout_log,omitempty"`
	StderrLog       string      `json:"stderr_log,omitempty"`
	OutputTruncated bool        `json:"output_truncated"`
}

type IntegrityReport struct {
	BeforeChecked   bool `json:"before_checked"`
	AfterChecked    bool `json:"after_checked"`
	WorktreeMutated bool `json:"worktree_mutated"`
}

type SecurityBoundary struct {
	OSSandboxEnforced bool     `json:"os_sandbox_enforced"`
	NetworkIsolated   bool     `json:"network_isolated"`
	Notes             []string `json:"notes"`
}

const DirectModeNote = "Direct mode has no Git commit binding or final delivery gate."

func Limitations() []string {
	return []string{
		"Structured argv, private HOME and TMPDIR, and credential filtering provide process hygiene. Test code can still access host files and the network.",
		"Pre/post worktree checks observe Git state at two points. Ignored files, temporary and external files, and processes escaping their process group can evade observation.",
		"Anti-Skip observes reported skips and completed tests. It cannot prove that tests have not been weakened.",
	}
}

func reportNotes(bound, sandbox bool) []string {
	notes := boundaryNotes(bound)
	if sandbox {
		notes = append(notes, "macOS restricts writes to private verifier HOME and TMPDIR. Reads and network remain open.")
	}
	return notes
}
func boundaryNotes(gitBound bool) []string {
	notes := Limitations()
	if !gitBound {
		notes = append(notes, DirectModeNote)
	}
	return notes
}

type Request struct {
	// CheckIntegrity observes the workspace after each attempted command.
	CheckIntegrity   func(context.Context) error
	VerifyID         string
	Workspace        string
	ArtifactDir      string
	CheckpointID     string
	VerifiedCommit   string
	GitCommitBound   bool
	PlanVersion      int
	CommandSetSHA256 string
	Commands         []CommandSpec
	DefaultTimeoutMs int64
	ChangedTestFiles []string
}

type Report struct {
	VerifyID         string           `json:"verify_id"`
	CheckpointID     string           `json:"checkpoint_id"`
	VerifiedCommit   string           `json:"verified_commit"`
	GitCommitBound   bool             `json:"git_commit_bound"`
	PlanVersion      int              `json:"plan_version"`
	CommandSetSHA256 string           `json:"command_set_sha256"`
	Commands         []CommandSpec    `json:"commands"`
	Results          []CommandResult  `json:"results"`
	Passed           bool             `json:"passed"`
	Simulated        bool             `json:"simulated"`
	FailureKind      FailureKind      `json:"failure_kind,omitempty"`
	ChangedTestFiles []string         `json:"changed_test_files"`
	Integrity        IntegrityReport  `json:"integrity"`
	SecurityBoundary SecurityBoundary `json:"security_boundary"`
}

func (r Report) Clone() Report {
	r.Commands = slices.Clone(r.Commands)
	for i := range r.Commands {
		r.Commands[i] = r.Commands[i].Clone()
	}
	r.Results = slices.Clone(r.Results)
	for i := range r.Results {
		result := &r.Results[i]
		result.Argv = slices.Clone(result.Argv)
		result.EffectiveArgv = slices.Clone(result.EffectiveArgv)
		result.TestStats.SkippedNames = slices.Clone(result.TestStats.SkippedNames)
		result.TestStats.PackagesNoTests = slices.Clone(result.TestStats.PackagesNoTests)
	}
	r.ChangedTestFiles = slices.Clone(r.ChangedTestFiles)
	r.SecurityBoundary.Notes = slices.Clone(r.SecurityBoundary.Notes)
	return r
}

type Runner struct{}

func (Runner) Run(ctx context.Context, req Request) (Report, error) {
	sandbox := req.GitCommitBound && runtime.GOOS == "darwin"
	report := Report{
		VerifyID: req.VerifyID, PlanVersion: req.PlanVersion, CheckpointID: req.CheckpointID,
		VerifiedCommit: req.VerifiedCommit, GitCommitBound: req.GitCommitBound,
		CommandSetSHA256: req.CommandSetSHA256, Commands: req.Commands, Results: []CommandResult{},
		ChangedTestFiles: req.ChangedTestFiles, SecurityBoundary: SecurityBoundary{OSSandboxEnforced: sandbox, Notes: reportNotes(req.GitCommitBound, sandbox)},
	}
	report = report.Clone()
	stop := func(kind FailureKind, err error) (Report, error) {
		report.FailureKind = kind
		return report, err
	}
	if ctx.Err() != nil {
		return stop(Canceled, ctx.Err())
	}
	if len(req.Commands) == 0 {
		return stop(MissingCommands, ErrMissingCommands)
	}
	if err := CheckInputs(req.Commands); err != nil {
		return stop(IntegrityError, err)
	}
	if err := validateCommandSet(req.Commands, req.CommandSetSHA256); err != nil {
		return stop(IntegrityError, err)
	}
	if err := ValidateTimeoutMs(req.DefaultTimeoutMs); err != nil {
		return stop(EnvError, err)
	}
	if req.Workspace == "" || req.ArtifactDir == "" {
		return stop(EnvError, errors.New("verification workspace and artifact directory are required"))
	}
	workspace, err := filepath.Abs(req.Workspace)
	if err == nil {
		workspace, err = filepath.EvalSymlinks(workspace)
	}
	if err == nil {
		_, err = containedDir(workspace, workspace)
	}
	if err != nil {
		return stop(EnvError, fmt.Errorf("verification workspace: %w", err))
	}
	artifact, err := filepath.Abs(req.ArtifactDir)
	if err != nil {
		return stop(EnvError, err)
	}
	info, err := os.Lstat(artifact)
	if err != nil || !hostfs.PrivateDir(artifact, info) {
		return stop(EnvError, errors.New("verification artifact directory must be a private directory"))
	}
	env, err := isolatedEnv(artifact)
	if err != nil {
		return stop(EnvError, err)
	}
	redactor := hostRedactor()
	for i, spec := range req.Commands {
		if ctx.Err() != nil {
			return stop(Canceled, ctx.Err())
		}
		result, err := runCommand(ctx, workspace, artifact, env, redactor, req.DefaultTimeoutMs, i+1, spec, sandbox)
		report.Results = append(report.Results, result)
		if req.CheckIntegrity != nil {
			if err := req.CheckIntegrity(ctx); err != nil {
				return stop(IntegrityError, err)
			}
		}
		switch result.FailureKind {
		case Canceled, EnvError, IntegrityError:
			return stop(result.FailureKind, err)
		case "":
		default:
			if report.FailureKind == "" {
				report.FailureKind = result.FailureKind
			}
		}
	}
	if ctx.Err() != nil {
		return stop(Canceled, ctx.Err())
	}
	report.Passed = report.FailureKind == ""
	return report, nil
}

func isolatedEnv(artifact string) (map[string]string, error) {
	env := map[string]string{"LC_ALL": "C", "TERM": "dumb", "GOENV": "off", "GOTOOLCHAIN": "local"}
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			path = append(path, dir)
		}
	}
	env["PATH"] = strings.Join(path, string(os.PathListSeparator))
	for _, key := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT"} {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	for key, name := range map[string]string{"HOME": "home", "TMPDIR": "tmp"} {
		dir := filepath.Join(artifact, name)
		if err := hostfs.Mkdir(dir, 0700); err != nil {
			return nil, fmt.Errorf("create private %s: %w", key, err)
		}
		env[key] = dir
	}
	if runtime.GOOS == "windows" {
		env["USERPROFILE"], env["TEMP"], env["TMP"] = env["HOME"], env["TMPDIR"], env["TMPDIR"]
		env["LOCALAPPDATA"] = filepath.Join(env["HOME"], "AppData", "Local")
		env["APPDATA"] = filepath.Join(env["HOME"], "AppData", "Roaming")
		env["SYSTEMROOT"] = os.Getenv("SYSTEMROOT")
		env["PATHEXT"] = ".EXE"
	}
	return env, nil
}

func hostRedactor() executor.Redactor {
	values := make(map[string]string)
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		if sensitiveEnv(name) || strings.Contains(strings.ToUpper(name), "PROXY") {
			name = "SECRET_" + name
		}
		values[name] = value
	}
	return executor.NewRedactor(values)
}

func containedDir(root, target string) (string, error) {
	resolved, err := resolveWithin(root, target)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("verification working path must be a directory")
	}
	return resolved, nil
}

func resolveWithin(root, target string) (string, error) {
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || !relativePath(rel) {
		return "", errors.New("verification path escapes the workspace")
	}
	return resolved, nil
}

func resolveExecutable(root, dir, path, program string) (string, error) {
	executable := func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && hostfs.Executable(info)
	}
	if runtime.GOOS == "windows" {
		program = filepath.FromSlash(program)
		if filepath.Ext(program) == "" {
			program += ".exe"
		}
		if !filepath.IsAbs(program) && !filepath.IsLocal(program) {
			return "", errors.New("unsafe Windows executable path")
		}
	}
	if strings.ContainsRune(program, filepath.Separator) {
		target := program
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		// An explicitly absolute system executable is trusted only through PATH.
		resolved, err := resolveWithin(root, target)
		if err == nil && executable(resolved) {
			return resolved, nil
		}
		if filepath.IsAbs(program) && filepath.Clean(program) == program &&
			slices.Contains(filepath.SplitList(path), filepath.Dir(program)) && executable(program) {
			return program, nil
		}
	} else {
		for _, entry := range filepath.SplitList(path) {
			target := filepath.Join(entry, program)
			if executable(target) {
				return target, nil
			}
		}
	}
	return "", errors.New("verification executable is unavailable or outside the trusted paths")
}

func runCommand(ctx context.Context, workspace, artifact string, base map[string]string, redactor executor.Redactor, timeoutMs int64, seq int, spec CommandSpec, sandbox bool) (CommandResult, error) {
	effective, goTest := InstrumentGoTest(spec.Argv)
	result := CommandResult{ID: spec.ID, Argv: slices.Clone(spec.Argv), EffectiveArgv: effective, ExitCode: -1}
	fail := func(kind FailureKind, err error) (CommandResult, error) {
		result.FailureKind = kind
		result.FailureExcerpt = bounded(redactor.String(err.Error()), maxExcerpt)
		return result, errors.New(result.FailureExcerpt)
	}
	dir, err := containedDir(workspace, filepath.Join(workspace, spec.Workdir))
	if err != nil {
		return fail(EnvError, fmt.Errorf("verification workdir: %w", err))
	}
	if goTest {
		if chdir, end := leadingChdir(effective); end > 2 {
			if _, err := containedDir(workspace, filepath.Join(dir, chdir)); err != nil {
				return fail(EnvError, fmt.Errorf("go test chdir: %w", err))
			}
		}
	}
	path, err := resolveExecutable(workspace, dir, base["PATH"], effective[0])
	if err != nil {
		return fail(EnvError, err)
	}
	// Reject shell aliases reached through filesystem symlinks as well.
	resolved, err := canonicalExecutable(path)
	if err != nil {
		return fail(EnvError, fmt.Errorf("resolve verification executable %q: %w", path, err))
	}
	target := CommandSpec{ID: spec.ID, Kind: spec.Kind, Argv: append([]string{resolved}, effective[1:]...)}
	if err := ValidateCommandSpec(target); err != nil {
		return fail(EnvError, err)
	}
	if goExecutable(resolved) && !goExecutable(effective[0]) {
		return fail(EnvError, errors.New("invoke the Go tool using its go entrypoint"))
	}

	cmd := exec.Command(path, effective[1:]...)
	if sandbox {
		home, e := filepath.EvalSymlinks(base["HOME"])
		if e != nil {
			return fail(EnvError, e)
		}
		tmp, e := filepath.EvalSymlinks(base["TMPDIR"])
		if e != nil {
			return fail(EnvError, e)
		}
		profile := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null")(subpath (param "HOME"))(subpath (param "TMP")))`
		args := []string{"-D", "HOME=" + home, "-D", "TMP=" + tmp, "-p", profile, path}
		cmd = exec.Command("/usr/bin/sandbox-exec", append(args, effective[1:]...)...)
		base["GOCACHE"] = filepath.Join(tmp, "go-cache")
		base["PYTHONDONTWRITEBYTECODE"] = "1"
	}
	cmd.Dir = dir
	for name, value := range base {
		if _, overridden := spec.Env[name]; !overridden {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	for name, value := range spec.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	slices.Sort(cmd.Env)
	cmd.WaitDelay = 250 * time.Millisecond

	stdoutName := fmt.Sprintf("check-%03d-stdout.log", seq)
	stderrName := fmt.Sprintf("check-%03d-stderr.log", seq)
	stdout, err := openLog(artifact, stdoutName, goTest, spec.Kind == KindTest)
	if err != nil {
		return fail(EnvError, err)
	}
	defer stdout.file.Close()
	stderr, err := openLog(artifact, stderrName, false, spec.Kind == KindTest && !goTest)
	if err != nil {
		return fail(EnvError, err)
	}
	defer stderr.file.Close()
	result.StdoutLog, result.StderrLog = stdoutName, stderrName
	cmd.Stdout, cmd.Stderr = stdout, stderr

	if spec.TimeoutMs > 0 {
		timeoutMs = spec.TimeoutMs
	}
	if timeoutMs == 0 {
		timeoutMs = DefaultTimeoutMs
	}
	if ctx.Err() != nil {
		return fail(Canceled, ctx.Err())
	}
	start := time.Now()
	group, err := process.Start(cmd, nil, true)
	if err != nil {
		return fail(EnvError, err)
	}
	defer group.Close()
	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waited bool
	select {
	case err = <-done:
		waited = true
	case <-ctx.Done():
	case <-timer.C:
		result.TimedOut = true
	}
	cleanupErr := executor.TerminateProcessGroup(group)
	if !waited {
		err = <-done
	}
	result.DurationMs = time.Since(start).Milliseconds()
	result.ExitCode = cmd.ProcessState.ExitCode()
	stdout.finish()
	stderr.finish()
	result.TestStats = stdout.stats
	if !goTest && spec.Kind == KindTest {
		result.TestStats.SkippedNames = append(result.TestStats.SkippedNames, stderr.stats.SkippedNames...)
		result.TestStats.normalize()
		result.TestStats.SkippedNames = slices.Compact(result.TestStats.SkippedNames)
		result.TestStats.Skipped = len(result.TestStats.SkippedNames)
	}
	result.OutputTruncated = stdout.truncated || stderr.truncated
	if ctx.Err() != nil {
		result.TimedOut = false
		return fail(Canceled, ctx.Err())
	}
	if cleanupErr != nil || stdout.err != nil || stderr.err != nil || (!result.TimedOut && errors.Is(err, exec.ErrWaitDelay)) {
		result.TimedOut = false
		return fail(EnvError, errors.Join(cleanupErr, stdout.err, stderr.err, err))
	}
	if !result.TimedOut && result.ExitCode == 0 && !spec.AllowSkip && (stdout.unobservable || stderr.unobservable) {
		return fail(IntegrityError, errors.New("verification test output exceeded the observation limit"))
	}
	result.FailureKind = observedFailure(result, spec, goTest)
	if result.FailureKind != "" {
		diagnostic := strings.TrimSpace(string(stdout.tail) + "\n" + string(stderr.tail))
		result.FailureExcerpt = bounded(redactor.String(diagnostic), maxExcerpt)
	}
	return result, nil
}

func observedFailure(result CommandResult, spec CommandSpec, goTest bool) FailureKind {
	switch {
	case result.TimedOut:
		return CommandTimedOut
	case result.ExitCode != 0 || result.TestStats.Failed > 0:
		return CommandFailed
	case !spec.AllowSkip && len(result.TestStats.SkippedNames) > 0:
		return TestSkipped
	case !spec.AllowSkip && goTest && result.TestStats.Executed == 0:
		return ZeroTestsExecuted
	default:
		return ""
	}
}

type logStream struct {
	file                              *os.File
	goTest, textTest                  bool
	written                           int
	truncated, unobservable, dropping bool
	err                               error
	line, tail                        []byte
	stats                             TestStats
}

func openLog(dir, name string, goTest, textTest bool) (*logStream, error) {
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	return &logStream{file: file, goTest: goTest, textTest: textTest}, nil
}

func (s *logStream) Write(p []byte) (int, error) {
	n := min(len(p), maxRawLog-s.written)
	if n > 0 && s.err == nil {
		_, s.err = s.file.Write(p[:n])
		s.written += n
	}
	s.truncated = s.truncated || n < len(p)
	for rest := p; len(rest) > 0; {
		line, remainder, complete := bytes.Cut(rest, []byte{'\n'})
		if len(s.line)+len(line) > maxOutputLine {
			s.dropping = true
			s.unobservable = s.unobservable || s.goTest || s.textTest
		}
		if !s.dropping {
			s.line = append(s.line, line...)
		}
		if complete {
			s.finishLine()
		}
		rest = remainder
	}
	return len(p), nil
}

func (s *logStream) finish() {
	if len(s.line) > 0 {
		s.finishLine()
	}
	s.stats.normalize()
	s.err = errors.Join(s.err, s.file.Sync())
}

var harnessTime = regexp.MustCompile(`[ \t]\(?[0-9]+(?:\.[0-9]+)?s\)?$`)

func (s *logStream) finishLine() {
	line := s.line
	defer func() {
		s.line = s.line[:0]
		s.dropping = false
	}()
	if s.dropping {
		return
	}
	if s.goTest {
		s.stats.addGoEvent(line)
		var event struct{ Action, Output string }
		if json.Unmarshal(line, &event) == nil {
			if event.Action != "output" && event.Action != "build-output" {
				return
			}
			line = bytes.TrimRight([]byte(event.Output), "\r\n")
			for _, prefix := range []string{"ok\t", "FAIL\t", "--- PASS:", "--- FAIL:", "--- SKIP:"} {
				if bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte(prefix)) {
					line = harnessTime.ReplaceAll(line, nil)
					break
				}
			}
		}
	} else if s.textTest {
		for _, name := range DetectTextSkips(line, nil) {
			if !slices.Contains(s.stats.SkippedNames, name) {
				s.stats.SkippedNames = append(s.stats.SkippedNames, name)
			}
		}
	}
	if len(line) == 0 {
		return
	}
	s.tail = append(s.tail, bytes.TrimRight(line, "\r\n")...)
	s.tail = append(s.tail, '\n')
	if len(s.tail) > maxExcerpt {
		s.tail = append(s.tail[:0], s.tail[len(s.tail)-maxExcerpt:]...)
	}
}

func bounded(text string, n int) string {
	return strings.ToValidUTF8(text[:min(len(text), n)], "")
}

func FormatFailureFeedback(report Report) string {
	var feedback strings.Builder
	redactor := hostRedactor()
	feedback.WriteString("Command verification failed. Repair the code and tests against the same verification commands.")
	for _, result := range report.Results {
		if result.FailureKind == "" {
			continue
		}
		fmt.Fprintf(&feedback, "\n%s: %s (exit %d)", result.ID, result.FailureKind, result.ExitCode)
		feedback.WriteString("\nEffective argv")
		for _, arg := range result.EffectiveArgv {
			if feedback.Len() >= 8192 {
				break
			}
			fmt.Fprintf(&feedback, " %q", bounded(redactor.String(arg), 512))
		}
		for _, name := range result.TestStats.SkippedNames {
			if feedback.Len() >= 8192 {
				break
			}
			fmt.Fprintf(&feedback, "\nReported skip %s", bounded(redactor.String(name), 512))
		}
		if result.FailureExcerpt != "" {
			fmt.Fprintf(&feedback, "\n%s", result.FailureExcerpt)
		}
		if feedback.Len() >= 8192 {
			break
		}
	}
	return bounded(feedback.String(), 8192)
}

var (
	verifyIDPattern   = regexp.MustCompile(`^verify-[0-9]{3,}$`)
	checkpointPattern = regexp.MustCompile(`^cp-[0-9]{3,}$`)
	commitPattern     = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)
)

func validateCommandSet(commands []CommandSpec, digest string) error {
	ids := make(map[string]bool)
	seenPlan := false
	for _, command := range commands {
		if err := ValidateCommandSpec(command); err != nil {
			return err
		}
		if ids[command.ID] || (command.Source != SourcePlan && (command.Source != SourceCLI || seenPlan)) {
			return errors.New("invalid verification command order, source or duplicate ID")
		}
		ids[command.ID] = true
		seenPlan = seenPlan || command.Source == SourcePlan
	}
	computed, err := commandSetDigest(commands)
	if err != nil {
		return err
	}
	if digest != computed {
		return errors.New("verification command set SHA-256 mismatch")
	}
	return nil
}

func (r Report) Validate() error { return ValidateReportInvariants(r) }

func ValidateReportInvariants(r Report) error {
	if !verifyIDPattern.MatchString(r.VerifyID) || r.PlanVersion < 1 || len(r.Commands) == 0 ||
		r.Simulated || (r.SecurityBoundary.OSSandboxEnforced && !r.GitCommitBound) || r.SecurityBoundary.NetworkIsolated ||
		!slices.Equal(r.SecurityBoundary.Notes, reportNotes(r.GitCommitBound, r.SecurityBoundary.OSSandboxEnforced)) {
		return errors.New("invalid command verification report identity or security boundary")
	}
	if r.GitCommitBound {
		if !checkpointPattern.MatchString(r.CheckpointID) || !commitPattern.MatchString(r.VerifiedCommit) ||
			!r.Integrity.BeforeChecked || (r.Passed && !r.Integrity.AfterChecked) {
			return errors.New("invalid command verification Git binding")
		}
	} else if r.CheckpointID != "" || r.VerifiedCommit != "" || r.Integrity != (IntegrityReport{}) {
		return errors.New("direct verification cannot claim Git integrity")
	}
	if r.Integrity.WorktreeMutated != (r.FailureKind == WorktreeMutated) || (r.Integrity.WorktreeMutated && r.Integrity.AfterChecked) {
		return errors.New("inconsistent verification mutation status")
	}
	if err := validateCommandSet(r.Commands, r.CommandSetSHA256); err != nil {
		return err
	}
	if len(r.Results) > len(r.Commands) || r.Passed != (r.FailureKind == "") {
		return errors.New("inconsistent verification result count or status")
	}
	var expected FailureKind
	for i, result := range r.Results {
		spec := r.Commands[i]
		effective, goTest := InstrumentGoTest(spec.Argv)
		stats := result.TestStats
		if result.ID != spec.ID || !slices.Equal(result.Argv, spec.Argv) || !slices.Equal(result.EffectiveArgv, effective) ||
			result.DurationMs < 0 || result.ExitCode < -1 || len(result.FailureExcerpt) > maxExcerpt ||
			stats.Executed < 0 || stats.Passed < 0 || stats.Failed < 0 || stats.Skipped < len(stats.SkippedNames) ||
			(goTest && (stats.Executed != stats.Passed+stats.Failed+stats.Skipped || (stats.Skipped > 0 && len(stats.SkippedNames) == 0))) ||
			!sortedUnique(stats.SkippedNames) || !sortedUnique(stats.PackagesNoTests) {
			return errors.New("invalid command result evidence")
		}
		if result.StdoutLog != "" || result.StderrLog != "" {
			if result.StdoutLog != fmt.Sprintf("check-%03d-stdout.log", i+1) || result.StderrLog != fmt.Sprintf("check-%03d-stderr.log", i+1) {
				return errors.New("invalid command log identity")
			}
		}
		switch result.FailureKind {
		case EnvError, Canceled, IntegrityError:
			if i != len(r.Results)-1 || (r.FailureKind != result.FailureKind && r.FailureKind != WorktreeMutated && r.FailureKind != IntegrityError) || result.TimedOut {
				return errors.New("inconsistent non-repairable command result")
			}
			expected = result.FailureKind
		default:
			if result.StdoutLog == "" || result.FailureKind != observedFailure(result, spec, goTest) {
				return errors.New("command outcome contradicts observed evidence")
			}
			if expected == "" {
				expected = result.FailureKind
			}
		}
	}
	switch r.FailureKind {
	case WorktreeMutated, IntegrityError, Canceled:
		// A postcondition or parent cancellation can override command outcomes.
	case EnvError:
		if len(r.Results) > 0 && expected != EnvError {
			return errors.New("environment error lacks command evidence")
		}
	default:
		if len(r.Results) != len(r.Commands) || expected != r.FailureKind {
			return errors.New("verification outcome contradicts command results")
		}
	}
	return nil
}

func sortedUnique(values []string) bool {
	return slices.IsSorted(values) && len(values) == len(slices.Compact(slices.Clone(values)))
}

var _ io.Writer = (*logStream)(nil)
