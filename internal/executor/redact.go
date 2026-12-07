package executor

import (
	"maps"
	"slices"
	"sort"
	"strings"
)

func sensitiveEnvName(name string) bool {
	name = strings.ToUpper(name)
	for _, marker := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "PRIVATE"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// NonSensitiveEnvNames is a sorted list of environment names suitable for
// metadata. It omits sensitive names and never returns any values.
func NonSensitiveEnvNames(env map[string]string) []string {
	var names []string
	for name := range env {
		if !sensitiveEnvName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Redactor replaces credentials drawn from sensitive environment variables. It
// is safe for concurrent use. Raw subprocess logs intentionally bypass it.
type Redactor struct {
	replacer *strings.Replacer
}

func NewRedactor(env map[string]string) Redactor {
	values := make(map[string]struct{})
	for name, value := range env {
		if value != "" && sensitiveEnvName(name) {
			values[value] = struct{}{}
		}
	}
	secrets := slices.Collect(maps.Keys(values))
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	var pairs []string
	for _, secret := range secrets {
		pairs = append(pairs, secret, "[REDACTED]")
	}
	if len(pairs) == 0 {
		return Redactor{}
	}
	return Redactor{replacer: strings.NewReplacer(pairs...)}
}

func (r Redactor) String(value string) string {
	if r.replacer == nil {
		return value
	}
	return r.replacer.Replace(value)
}

// Reported sanitizes a copy of the agent's self-report before exposure to callers.
func (r Redactor) Reported(report ReportedOutcome) ReportedOutcome {
	report.Summary = r.String(report.Summary)
	report.ErrorType = r.String(report.ErrorType)
	report.ErrorDetail = r.String(report.ErrorDetail)
	report.FilesChanged = r.redactStrings(report.FilesChanged)
	report.CommandsRun = r.redactStrings(report.CommandsRun)
	report.RisksOrNotes = r.redactStrings(report.RisksOrNotes)
	return report
}

func (r Redactor) redactStrings(values []string) []string {
	values = slices.Clone(values)
	for i, value := range values {
		values[i] = r.String(value)
	}
	return values
}
