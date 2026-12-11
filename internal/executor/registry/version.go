package registry

import (
	"context"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
)

type SemVer = cepp.SemVer

func ParseSemVer(value string) (SemVer, error) { return cepp.ParseSemVer(value) }
func CompareSemVer(a, b SemVer) int            { return cepp.CompareSemVer(a, b) }

// VersionSupport retains the Core JSON presentation while sharing validation.
type VersionSupport struct {
	VerifiedVersions     []string `json:"verified_versions"`
	MinVersion           string   `json:"min_version,omitempty"`
	IncompatibleVersions []string `json:"incompatible_versions,omitempty"`
}

func (s VersionSupport) Validate() error { return cepp.VersionSupport(s).Validate() }

type CompatibilityStatus string

const (
	CompatibilityVerified     CompatibilityStatus = "verified"
	CompatibilityUnknown      CompatibilityStatus = "unknown"
	CompatibilityIncompatible CompatibilityStatus = "incompatible"
	CompatibilityProbeFailed  CompatibilityStatus = "probe_failed"
)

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

// ProbeBinaryVersion converts SDK probe evidence to the Core compatibility report.
func ProbeBinaryVersion(ctx context.Context, binaryPath string, args []string, extract func(string) string) CLIVersionReport {
	probe := plugin.ProbeBinaryVersion(ctx, binaryPath, args, extract)
	report := CLIVersionReport{BinaryPath: probe.BinaryPath, BinarySHA256: probe.BinarySHA256,
		Raw: probe.Raw, Normalized: probe.Normalized, ProbeOK: probe.ProbeOK}
	if !probe.ProbeOK {
		return report.failed(probe.ProbeError)
	}
	return report
}
