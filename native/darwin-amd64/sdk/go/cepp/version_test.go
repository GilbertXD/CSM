package cepp

import "testing"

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
