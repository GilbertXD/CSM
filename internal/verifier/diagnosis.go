package verifier

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Diagnosis is separate from the execution result. A check owner is only a
// candidate for repair when there is positive evidence of a code defect.
type Diagnosis struct {
	Category    string `json:"category"`
	Fingerprint string `json:"fingerprint"`
	Repairable  bool   `json:"repairable"`
}

var (
	tempPart  = regexp.MustCompile(`(?i)(/verify-|/[a-z0-9_-]+-verify-|\.timestamp-|/tmp/)[a-z0-9_-]+`)
	noise     = regexp.MustCompile(`\x1b\[[0-9;]*m|\b[0-9]+(\.[0-9]+)?(ms|s)\b|\bpid[=: ]+[0-9]+`)
	compiler  = regexp.MustCompile(`(?im)^.*(?:\.[a-z0-9]+\(\d+,\d+\): error TS\d+:|\.[a-z0-9]+:\d+(:\d+)?: (?:error:|undefined:|cannot |syntax error|declared and not used|too many arguments|not enough arguments|missing return|invalid operation))`)
	assertion = regexp.MustCompile(`(?im)^\s*(?:AssertionError(?:[: ]|$)|--- FAIL: Test|FAIL\s+\S+\.(test|spec)\.[jt]sx?\b)`)
)

func Diagnose(report Report) Diagnosis {
	d := Diagnosis{Category: "unknown"}
	if report.FailureKind == EnvError {
		d.Category = string(EnvError)
	}
	if len(report.Results) != 1 {
		return d
	}
	r := report.Results[0]
	msg := strings.TrimSpace(noise.ReplaceAllString(r.FailureExcerpt, ""))
	s := strings.ToLower(msg)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(s, w) {
				return true
			}
		}
		return false
	}
	reason := msg
	switch {
	case r.FailureKind != CommandFailed:
		d.Category = string(r.FailureKind)
	case has("eperm", "eacces", "operation not permitted", "permission denied", "read-only file system"):
		d.Category = "permission_error"
		if report.SecurityBoundary.OSSandboxEnforced && has("failed to load config", "node_modules/.vite-temp/", "cannot create cache", "failed to initialize build cache") {
			d.Category = "sandbox_error"
		}
	case has("no space left on device", "too many open files", "out of memory"):
		d.Category = "infrastructure_error"
	case has("i/o timeout", "connection refused", "network is unreachable", "temporary failure in name resolution", "could not resolve host", "tls handshake timeout"):
		d.Category = "network_error"
	case has("cannot find module", "cannot find package", "module not found", "no required module provides package", "module lookup disabled", "command not found", "no such file or directory", "modulenotfounderror", "cannot open shared object"):
		d.Category = "dependency_error"
	case has("failed to load config", "error loading config", "startup error", "no test files found", "unrecognized option"):
		d.Category = "verification_config_error"
	case len(r.Argv) > 0 && filepath.Base(r.Argv[0]) == "cmp" && r.ExitCode == 1:
		// POSIX cmp reserves 1 for a content mismatch, >1 for errors.
		d.Category, d.Repairable = "contract_mismatch", true
	case compiler.MatchString(msg):
		d.Category, d.Repairable = "code_error", true
		reason = compiler.FindString(msg)
	case r.TestStats.Failed > 0 || assertion.MatchString(msg):
		d.Category, d.Repairable = "test_failure", true
	}
	d.Fingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s", report.CommandSetSHA256, d.Category, r.ExitCode, tempPart.ReplaceAllString(reason, "$1*")))))
	return d
}
