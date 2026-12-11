package registry

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	probeRawLimit    = 256
	probeOutputLimit = 8 << 10
)

func TestSemVerPrecedence(t *testing.T) {
	for _, ordered := range [][]string{
		{"0.174.0-alpha.2", "0.174.0-alpha.17", "0.174.0-beta.1", "0.174.0-rc.1", "0.174.0"},
		{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0"},
		{"1.0.0-999999999999999999999", "1.0.0-1000000000000000000000", "1.0.0-01a", "1.0.0-A", "1.0.0-a"},
		{"1.9.999", "1.10.0", "1.10.1", "2.0.0", "999999999999999999999.0.0", "1000000000000000000000.0.0"},
	} {
		for i := 1; i < len(ordered); i++ {
			a, b := requireSemVer(t, ordered[i-1]), requireSemVer(t, ordered[i])
			if CompareSemVer(a, b) >= 0 || CompareSemVer(b, a) <= 0 || CompareSemVer(a, a) != 0 {
				t.Errorf("unexpected precedence for %s and %s", a, b)
			}
		}
	}
	bare := requireSemVer(t, "1.2.3-rc.1")
	withBuild := requireSemVer(t, "1.2.3-rc.1+build.007")
	if CompareSemVer(bare, withBuild) != 0 || CompareSemVer(withBuild, bare) != 0 {
		t.Error("build metadata affected precedence")
	}
}

func requireSemVer(t *testing.T, value string) SemVer {
	t.Helper()
	version, err := ParseSemVer(value)
	if err != nil || version.String() != value {
		t.Fatalf("parse %q: %s (%v)", value, version, err)
	}
	return version
}

func TestParseInvalidSemVer(t *testing.T) {
	for _, value := range []string{
		"", "1.2", "1.2.3.4", "v1.2.3", "01.2.3", "1.02.3", "1.2.03",
		"1.2.3-", "1.2.3-rc.01", "1.2.3-a..b", "1.2.3-a_b", "1.2.3-a.β",
		"1.2.3+", "1.2.3+build.", "1.2.3+build+again", " 1.2.3", "1.2.3\n",
	} {
		if _, err := ParseSemVer(value); err == nil {
			t.Errorf("accepted invalid SemVer %q", value)
		}
	}
}

func TestEvaluateCompatibility(t *testing.T) {
	spec := VersionSupport{
		MinVersion:           "1.0.0-rc.2",
		VerifiedVersions:     []string{"1.0.0-rc.2", "1.0.0", "1.1.0", "0.9.0"},
		IncompatibleVersions: []string{"1.1.0"},
	}
	for _, tc := range []struct {
		name    string
		version string
		want    CompatibilityStatus
	}{
		{"verified_release", "1.0.0", CompatibilityVerified},
		{"verified_prerelease", "1.0.0-rc.2", CompatibilityVerified},
		{"unknown_prerelease", "1.0.0-rc.17", CompatibilityUnknown},
		{"unknown_release", "1.2.0", CompatibilityUnknown},
		{"unknown_build", "1.0.0+another.build", CompatibilityUnknown},
		{"incompatible_overrides_verified", "1.1.0", CompatibilityIncompatible},
		{"below_minimum_overrides_verified", "0.9.0", CompatibilityIncompatible},
		{"prerelease_below_minimum", "1.0.0-rc.1", CompatibilityIncompatible},
		{"no_output", "", CompatibilityProbeFailed},
		{"unparseable", "a.b.c", CompatibilityProbeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := EvaluateCompatibility(spec, CLIVersionReport{Raw: tc.version, Normalized: tc.version, ProbeOK: true})
			if report.Status != tc.want || report.ProbeOK != (tc.want != CompatibilityProbeFailed) || report.Reason == "" {
				t.Fatalf("unexpected compatibility report: %+v", report)
			}
			if report.Status == CompatibilityProbeFailed && report.ProbeError == "" {
				t.Error("probe failure omitted its diagnostic")
			}
			report.VerifiedVersions[0] = "9.9.9"
			if spec.VerifiedVersions[0] != "1.0.0-rc.2" {
				t.Error("report shared support rule storage")
			}
		})
	}
	report := EvaluateCompatibility(spec, CLIVersionReport{ProbeError: "test probe failed", Raw: "1.0.0", Normalized: "1.0.0", ProbeOK: true})
	if report.ProbeOK || report.Status != CompatibilityProbeFailed || report.Reason != "test probe failed" {
		t.Fatalf("probe failure was lost: %+v", report)
	}
	report = EvaluateCompatibility(VersionSupport{}, CLIVersionReport{Raw: "1.0.0", Normalized: "1.0.0", ProbeOK: true})
	if !report.ProbeOK || report.Status != CompatibilityUnknown {
		t.Fatalf("version without support evidence must be unknown: %+v", report)
	}
}

func TestVersionSupportValidation(t *testing.T) {
	for _, spec := range []VersionSupport{
		{MinVersion: "1.2", VerifiedVersions: []string{"1.0.0"}},
		{VerifiedVersions: []string{"1.0.0", ""}},
		{IncompatibleVersions: []string{"1.2.3-rc.01"}},
	} {
		if err := spec.Validate(); err == nil {
			t.Errorf("accepted invalid version support: %+v", spec)
		}
	}
	if err := (VersionSupport{MinVersion: "1.2.3-rc.1", VerifiedVersions: []string{"1.2.3-rc.2+build.01"}}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestProbeBinaryVersionIsolationAndDigest(t *testing.T) {
	parent := t.TempDir()
	personal := filepath.Join(parent, "personal-config")
	if err := os.WriteFile(personal, []byte("private configuration"), 0o600); err != nil {
		t.Fatal(err)
	}
	tempAlias := filepath.Join(t.TempDir(), "tmp-link")
	if err := os.Symlink(parent, tempAlias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CSM_PROBE_TOKEN", "private-token")
	t.Setenv("HTTP_PROXY", "http://private-proxy.invalid")
	t.Setenv("https_proxy", "http://private-proxy.invalid")
	t.Setenv("XDG_CONFIG_HOME", parent)
	t.Setenv("HOME", parent)
	t.Setenv("TMPDIR", tempAlias)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("TZ", "UTC")
	body := `
set -eu
[ "$1" = "--version" ]
[ "$PYTHONNOUSERSITE" = 1 ]
[ "$TZ" = UTC ]
[ "$PATH" = "/usr/bin:/bin" ]
[ -z "${CSM_PROBE_TOKEN+x}${HTTP_PROXY+x}${https_proxy+x}${XDG_CONFIG_HOME+x}" ]
[ "$TMPDIR" = "$HOME/tmp" ]
[ . -ef "$HOME" ]
[ ! -e "$HOME/personal-config" ]
[ "$(find "$HOME" -prune -perm 0700 -print)" = "$HOME" ]
[ "$(find "$TMPDIR" -prune -perm 0700 -print)" = "$TMPDIR" ]
printf 'tool\t1.2.3-rc.2\r\n'
printf 'ignored diagnostic\n' >&2
`
	path := probeScript(t, body)
	link := filepath.Join(parent, "linked-tool")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	report := ProbeBinaryVersion(t.Context(), link, []string{"--version"}, extractToolVersion)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("#!/bin/sh\n"+body)))
	if !report.ProbeOK || report.BinaryPath != canonical || report.BinarySHA256 != digest ||
		report.Raw != "tool 1.2.3-rc.2" || report.Normalized != "1.2.3-rc.2" {
		t.Fatalf("unexpected probe report: %+v", report)
	}
	entries, err := filepath.Glob(filepath.Join(parent, "csm-cli-version-*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("probe left temporary configuration behind: %v (%v)", entries, err)
	}
}

func TestProbeBinaryVersionOutputLimits(t *testing.T) {
	long := "tool 1.2.3 " + strings.Repeat("é", 200)
	path := probeScript(t, "printf '%s\\033\\n' '"+long+"'")
	report := ProbeBinaryVersion(t.Context(), path, []string{"--version"}, extractToolVersion)
	if !report.ProbeOK || len(report.Raw) > probeRawLimit || len(report.Raw) < probeRawLimit-1 ||
		!utf8.ValidString(report.Raw) || strings.ContainsFunc(report.Raw, unicode.IsControl) {
		t.Fatalf("raw output was not bounded and sanitized: %+v", report)
	}
	limit := "tool 1.2.3 " + strings.Repeat("x", probeOutputLimit-len("tool 1.2.3 "))
	if got := ProbeBinaryVersion(t.Context(), probeScript(t, "printf '%s' '"+limit+"'"), nil, extractToolVersion); !got.ProbeOK {
		t.Fatalf("output at the capture limit was rejected: %+v", got)
	}
	excess := probeScript(t, "printf '%s' '"+limit+"x'")
	report = ProbeBinaryVersion(t.Context(), excess, nil, extractToolVersion)
	if report.ProbeOK || report.Status != CompatibilityProbeFailed || !strings.Contains(report.ProbeError, "output limit") {
		t.Fatalf("oversized output was accepted: %+v", report)
	}
}

func TestProbeBinaryVersionErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body, reason string
	}{
		{"nonzero", "printf 'tool 1.2.3\n'; printf 'private-error\n' >&2; exit 7", "exited unsuccessfully"},
		{"empty", "exit 0", "no valid semantic version"},
		{"invalid", "printf 'tool private-error\n'", "no valid semantic version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := ProbeBinaryVersion(t.Context(), probeScript(t, tc.body), nil, extractToolVersion)
			if report.ProbeOK || report.Status != CompatibilityProbeFailed ||
				!strings.Contains(report.ProbeError, tc.reason) || report.Raw != "" {
				t.Fatalf("unexpected probe failure: %+v", report)
			}
		})
	}
	file := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(file, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Dir(file), file + "-missing"} {
		report := ProbeBinaryVersion(t.Context(), path, nil, extractToolVersion)
		if report.ProbeOK || report.Status != CompatibilityProbeFailed || report.ProbeError == "" {
			t.Fatalf("unexpected result probing a non-executable path: %+v", report)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	report := ProbeBinaryVersion(ctx, probeScript(t, "printf 'tool 1.2.3\n'"), nil, extractToolVersion)
	if report.ProbeOK || report.Status != CompatibilityProbeFailed || !strings.Contains(report.ProbeError, "canceled") {
		t.Fatalf("canceled probe was accepted: %+v", report)
	}
}

func TestProbeBinaryVersionKillsProcessGroupOnTimeout(t *testing.T) {
	// A second pipe tracks the child independently of the probe's stdout.
	fifo := filepath.Join(t.TempDir(), "child-fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	path := probeScript(t, `
(
	exec 3>"$1"
	printf 'ready\n' >&3
	exec /bin/sleep 5
) &
printf 'tool 1.2.3\n'
`)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	report := ProbeBinaryVersion(ctx, path, []string{fifo}, extractToolVersion)
	if report.ProbeOK || report.Status != CompatibilityProbeFailed || !strings.Contains(report.ProbeError, "timed out") {
		t.Fatalf("unexpected timeout report: %+v", report)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("probe did not honor the tighter context deadline")
	}
	var marker [16]byte
	n, err := syscall.Read(fd, marker[:])
	if err != nil || string(marker[:max(n, 0)]) != "ready\n" {
		t.Fatalf("child did not open the test pipe: %q (%v)", marker[:max(n, 0)], err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		n, err := syscall.Read(fd, marker[:])
		if n == 0 && err == nil {
			break
		}
		if !errors.Is(err, syscall.EAGAIN) {
			t.Fatalf("unexpected test pipe read: %d bytes (%v)", n, err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the probe child still holds the test pipe open")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func probeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "version-tool")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func extractToolVersion(output string) string {
	fields := strings.Fields(output)
	if len(fields) >= 2 && fields[0] == "tool" {
		return fields[1]
	}
	return ""
}
