package registry

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// SemVer is a parsed Semantic Versioning 2.0.0 version.
type SemVer struct {
	major, minor, patch string
	prerelease, build   string
}

var semVerPattern = regexp.MustCompile(
	`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`,
)

func ParseSemVer(value string) (SemVer, error) {
	match := semVerPattern.FindStringSubmatch(value)
	if match == nil {
		return SemVer{}, errors.New("invalid semantic version")
	}
	for identifier := range strings.SplitSeq(match[4], ".") {
		if len(identifier) > 1 && identifier[0] == '0' && numericIdentifier(identifier) {
			return SemVer{}, errors.New("numeric prerelease identifiers cannot have leading zeroes")
		}
	}
	return SemVer{major: match[1], minor: match[2], patch: match[3], prerelease: match[4], build: match[5]}, nil
}

func (v SemVer) String() string {
	value := v.major + "." + v.minor + "." + v.patch
	if v.prerelease != "" {
		value += "-" + v.prerelease
	}
	if v.build != "" {
		value += "+" + v.build
	}
	return value
}

// CompareSemVer compares precedence, ignoring build metadata.
func CompareSemVer(a, b SemVer) int {
	for _, pair := range [][2]string{{a.major, b.major}, {a.minor, b.minor}, {a.patch, b.patch}} {
		if order := compareNumericIdentifiers(pair[0], pair[1]); order != 0 {
			return order
		}
	}
	if a.prerelease == "" || b.prerelease == "" {
		// A release has higher precedence than any of its prereleases.
		return cmp.Compare(len(b.prerelease), len(a.prerelease))
	}
	return slices.CompareFunc(strings.Split(a.prerelease, "."), strings.Split(b.prerelease, "."), comparePrereleaseIdentifiers)
}

func numericIdentifier(value string) bool {
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return value != ""
}

func compareNumericIdentifiers(a, b string) int {
	// With no leading zeroes, digit count and digit order compare values of
	// any size without an integer conversion or overflow.
	if order := cmp.Compare(len(a), len(b)); order != 0 {
		return order
	}
	return strings.Compare(a, b)
}

func comparePrereleaseIdentifiers(a, b string) int {
	aNumeric, bNumeric := numericIdentifier(a), numericIdentifier(b)
	switch {
	case aNumeric && bNumeric:
		return compareNumericIdentifiers(a, b)
	case aNumeric:
		return -1
	case bNumeric:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

type CompatibilityStatus string

const (
	CompatibilityVerified     CompatibilityStatus = "verified"
	CompatibilityUnknown      CompatibilityStatus = "unknown"
	CompatibilityIncompatible CompatibilityStatus = "incompatible"
	CompatibilityProbeFailed  CompatibilityStatus = "probe_failed"
)

type VersionSupport struct {
	VerifiedVersions     []string `json:"verified_versions"`
	MinVersion           string   `json:"min_version,omitempty"`
	IncompatibleVersions []string `json:"incompatible_versions,omitempty"`
}

func (s VersionSupport) Validate() error {
	if s.MinVersion != "" {
		if _, err := ParseSemVer(s.MinVersion); err != nil {
			return fmt.Errorf("min_version: %w", err)
		}
	}
	for _, rule := range []struct {
		name     string
		versions []string
	}{{"verified_versions", s.VerifiedVersions}, {"incompatible_versions", s.IncompatibleVersions}} {
		for i, version := range rule.versions {
			if _, err := ParseSemVer(version); err != nil {
				return fmt.Errorf("%s[%d]: %w", rule.name, i, err)
			}
		}
	}
	return nil
}

type CLIVersionReport struct {
	BinaryPath       string              `json:"binary_path"`
	BinarySHA256     string              `json:"binary_sha256,omitempty"`
	Raw              string              `json:"raw"`
	Normalized       string              `json:"normalized"`
	Status           CompatibilityStatus `json:"status"`
	ProbeOK          bool                `json:"probe_ok"`
	ProbeError       string              `json:"probe_error,omitempty"`
	VerifiedVersions []string            `json:"verified_versions"`
	Reason           string              `json:"reason"`
}

func (r CLIVersionReport) failed(reason string) CLIVersionReport {
	r.Raw, r.Normalized = "", ""
	r.Status, r.ProbeOK = CompatibilityProbeFailed, false
	r.ProbeError, r.Reason = reason, reason
	return r
}

// EvaluateCompatibility applies precedence for the minimum and requires full
// version identity, including build metadata, for explicitly listed versions.
func EvaluateCompatibility(spec VersionSupport, probed CLIVersionReport) CLIVersionReport {
	probed.VerifiedVersions = slices.Clone(spec.VerifiedVersions)
	if !probed.ProbeOK || probed.ProbeError != "" || probed.Status == CompatibilityProbeFailed {
		reason := probed.ProbeError
		if reason == "" {
			reason = "CLI version probe failed."
		}
		return probed.failed(reason)
	}
	version, err := ParseSemVer(probed.Normalized)
	if err != nil || strings.TrimSpace(probed.Raw) == "" {
		return probed.failed("CLI version probe returned no valid semantic version.")
	}
	if err := spec.Validate(); err != nil {
		return probed.failed("Invalid executor version support rules.")
	}
	if spec.MinVersion != "" {
		minimum, _ := ParseSemVer(spec.MinVersion)
		if CompareSemVer(version, minimum) < 0 {
			probed.Status, probed.Reason = CompatibilityIncompatible, "CLI version is below the minimum supported version."
			return probed
		}
	}
	for _, value := range spec.IncompatibleVersions {
		if excluded, _ := ParseSemVer(value); version == excluded {
			probed.Status, probed.Reason = CompatibilityIncompatible, "CLI version is explicitly incompatible."
			return probed
		}
	}
	for _, value := range spec.VerifiedVersions {
		if verified, _ := ParseSemVer(value); version == verified {
			probed.Status, probed.Reason = CompatibilityVerified, "CLI version is verified."
			return probed
		}
	}
	probed.Status, probed.Reason = CompatibilityUnknown, "CLI version has no compatibility verification."
	return probed
}

const (
	probeTimeout     = 3 * time.Second
	probeOutputLimit = 8 << 10
	probeRawLimit    = 256
)

// ProbeBinaryVersion identifies an executable and probes its version from
// stdout in a temporary directory. EvaluateCompatibility applies the
// executor's support rules to the result.
func ProbeBinaryVersion(ctx context.Context, binaryPath string, args []string, extract func(string) string) CLIVersionReport {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	var report CLIVersionReport
	if err := ctx.Err(); err != nil {
		return report.failed(probeContextReason(err))
	}
	if !strings.ContainsRune(binaryPath, filepath.Separator) {
		found, err := exec.LookPath(binaryPath)
		if err != nil {
			return report.failed("CLI version probe could not find the executable.")
		}
		binaryPath = found
	}
	absolute, err := filepath.Abs(binaryPath)
	if err != nil {
		return report.failed("CLI version probe could not resolve the executable path.")
	}
	path, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return report.failed("CLI version probe could not resolve the executable path.")
	}
	report.BinaryPath = path
	report.BinarySHA256, err = hashExecutable(ctx, path)
	if ctx.Err() != nil {
		return report.failed(probeContextReason(ctx.Err()))
	}
	if err != nil {
		return report.failed("CLI version probe could not hash a regular executable file.")
	}

	dir, err := os.MkdirTemp("", "csm-cli-version-")
	if err != nil {
		return report.failed("CLI version probe could not create its temporary directory.")
	}
	defer os.RemoveAll(dir)
	if err := os.Mkdir(filepath.Join(dir, "tmp"), 0o700); err != nil {
		return report.failed("CLI version probe could not create its temporary directory.")
	}
	output, reason := runVersionProbe(ctx, absolute, args, dir)
	if reason != "" {
		return report.failed(reason)
	}
	if !utf8.Valid(output) || extract == nil {
		return report.failed("CLI version probe returned no valid semantic version.")
	}
	raw := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) && unicode.IsControl(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, string(output)))
	version, err := ParseSemVer(extract(raw))
	if err != nil || raw == "" {
		return report.failed("CLI version probe returned no valid semantic version.")
	}
	if ctx.Err() != nil {
		return report.failed(probeContextReason(ctx.Err()))
	}
	if len(raw) > probeRawLimit {
		end := probeRawLimit
		for !utf8.RuneStart(raw[end]) {
			end--
		}
		raw = raw[:end]
	}
	report.Raw, report.Normalized, report.ProbeOK = raw, version.String(), true
	return report
}

type probeReader struct {
	ctx context.Context
	io.Reader
}

func (r probeReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func hashExecutable(ctx context.Context, path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", errors.New("expected a regular executable file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, probeReader{ctx: ctx, Reader: file}); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func runVersionProbe(ctx context.Context, path string, args []string, dir string) ([]byte, string) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, "CLI version probe could not open its output pipe."
	}
	defer reader.Close()

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout = writer
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + filepath.Join(dir, "tmp"), "PYTHONNOUSERSITE=1"}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Own cancellation through both process exit and output collection.
	// A descendant can hold stdout open after the group leader exits.
	cmd.Cancel = nil
	err = cmd.Start()
	writer.Close()
	if ctx.Err() != nil && err != nil {
		return nil, probeContextReason(ctx.Err())
	}
	if err != nil {
		return nil, "CLI version probe could not start the executable."
	}
	killGroup := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		killGroup()
		reader.Close()
	})
	output, readErr := io.ReadAll(io.LimitReader(reader, probeOutputLimit+1))
	if readErr != nil || len(output) > probeOutputLimit {
		killGroup()
	}
	waitErr := cmd.Wait()
	if !stop() {
		<-done
	}
	switch {
	case ctx.Err() != nil:
		return nil, probeContextReason(ctx.Err())
	case len(output) > probeOutputLimit:
		return nil, "CLI version probe exceeded its output limit."
	case readErr != nil:
		return nil, "CLI version probe could not read its output."
	case waitErr != nil:
		return nil, "CLI version command exited unsuccessfully."
	default:
		return output, ""
	}
}

func probeContextReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "CLI version probe timed out."
	}
	return "CLI version probe was canceled."
}
