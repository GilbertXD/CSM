package cepp

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// SemVer is a parsed Semantic Versioning 2.0.0 version.
type SemVer struct {
	major, minor, patch string
	prerelease, build   string
}

var semVerPattern = regexp.MustCompile(
	`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`,
)

// ParseSemVer parses a Semantic Versioning 2.0.0 version.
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

// Validate checks that each declared version is syntactically valid.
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
