package verifier

import (
	"strings"
	"testing"
)

func TestDiagnose(t *testing.T) {
	cases := []struct {
		excerpt  string
		category string
		repair   bool
	}{
		{"failed to load config. EPERM: node_modules/.vite-temp/vitest.config.ts.timestamp-123-a.mjs", "sandbox_error", false},
		{"test.go:8:1: undefined: foo", "code_error", true},
		{"app.tsx(44,5): error TS2339: Property missing", "code_error", true},
		{"AssertionError: expected 5 but got 7", "test_failure", true},
		{"EPERM while processing assertion", "permission_error", false},
		{"download: i/o timeout", "network_error", false},
		{"Cannot find module 'vite'", "dependency_error", false},
		{"AssertionError: cannot find module 'vite'", "dependency_error", false},
		{"exit 1", "unknown", false},
	}
	for _, tc := range cases {
		r := Report{SecurityBoundary: SecurityBoundary{OSSandboxEnforced: true}, Results: []CommandResult{{ExitCode: 1, FailureKind: CommandFailed, FailureExcerpt: tc.excerpt}}}
		d := Diagnose(r)
		if d.Category != tc.category || d.Repairable != tc.repair {
			t.Fatal(tc, d)
		}
		r.Results[0].FailureExcerpt = strings.Replace(tc.excerpt, "123-a", "456-b", 1)
		if Diagnose(r).Fingerprint != d.Fingerprint {
			t.Fatal("unstable failure fingerprint")
		}
	}
}
