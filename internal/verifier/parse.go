package verifier

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
)

type CommandSource string
type CommandKind string
type FailureKind string

const (
	SourceCLI  CommandSource = "cli"
	SourcePlan CommandSource = "plan"

	KindTest   CommandKind = "test"
	KindLint   CommandKind = "lint"
	KindBuild  CommandKind = "build"
	KindCustom CommandKind = "custom"

	CommandFailed     FailureKind = "command_failed"
	CommandTimedOut   FailureKind = "command_timed_out"
	TestSkipped       FailureKind = "test_skipped"
	ZeroTestsExecuted FailureKind = "zero_tests_executed"
	WorktreeMutated   FailureKind = "worktree_mutated"
	MissingCommands   FailureKind = "missing_commands"
	EnvError          FailureKind = "env_error"
	Canceled          FailureKind = "canceled"
	IntegrityError    FailureKind = "integrity_error"
)

var ErrMissingCommands = errors.New("no verification commands configured")

type CommandSpec struct {
	InputArgs []int             `json:"input_args,omitempty"`
	Pinned    map[string]string `json:"pinned_inputs,omitempty"`
	ID        string            `json:"id"`
	Kind      CommandKind       `json:"kind"`
	Argv      []string          `json:"argv"`
	Workdir   string            `json:"workdir,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"`
	AllowSkip bool              `json:"allow_skip,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Source    CommandSource     `json:"source,omitempty"`
}

func (s CommandSpec) Clone() CommandSpec {
	s.Argv = slices.Clone(s.Argv)
	s.Env = maps.Clone(s.Env)
	s.Pinned = maps.Clone(s.Pinned)
	s.InputArgs = slices.Clone(s.InputArgs)
	return s
}

func ParseCommandString(raw string) ([]string, error) {
	// Apply the shorthand's metacharacter restriction even inside quotes.
	if strings.ContainsAny(raw, "|;><&\x60\r\n\x00") || strings.Contains(raw, "$(") {
		return nil, errors.New("shell metacharacters are forbidden in --verify-cmd")
	}
	var argv []string
	var token strings.Builder
	var quote rune
	started, escaped := false, false
	for _, c := range raw {
		switch {
		case escaped:
			token.WriteRune(c)
			escaped = false
		case c == '\\' && quote != '\'' && runtime.GOOS != "windows":
			started, escaped = true, true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				token.WriteRune(c)
			}
		case c == '\'' || c == '"':
			started, quote = true, c
		case unicode.IsSpace(c):
			if started {
				argv = append(argv, token.String())
				token.Reset()
				started = false
			}
		default:
			started = true
			token.WriteRune(c)
		}
	}
	if escaped || quote != 0 {
		return nil, errors.New("unterminated quote or escape in --verify-cmd")
	}
	if started {
		argv = append(argv, token.String())
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("verification command is empty")
	}
	for _, arg := range argv {
		if strings.Contains(arg, "$(") {
			return nil, errors.New("shell metacharacters are forbidden in --verify-cmd")
		}
	}
	return argv, nil
}

var commandID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidateTimeoutMs(ms int64) error {
	if ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("verification timeout is outside the supported range")
	}
	return nil
}

func relativePath(path string) bool {
	if !filepath.IsLocal(path) || strings.ContainsRune(path, 0) {
		return false
	}
	return !slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..")
}

func goExecutable(path string) bool {
	name := filepath.Base(path)
	return name == "go" || runtime.GOOS == "windows" && (strings.EqualFold(name, "go.exe") || strings.EqualFold(name, "go"))
}

func forbiddenEnv(name string) bool {
	name = strings.ToUpper(name)
	switch name {
	case "SYSTEMROOT", "WINDIR", "COMSPEC", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PATHEXT", "HOMEDRIVE", "HOMEPATH":
		return runtime.GOOS == "windows"
	case "PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LC_ALL", "TERM", "BASH_ENV", "ENV", "ZDOTDIR",
		"PYTHONSTARTUP", "NODE_OPTIONS", "PERL5OPT", "RUBYOPT", "GIT_SSH_COMMAND", "GIT_EDITOR",
		"GOFLAGS", "GOENV", "GOTOOLDIR", "GOROOT", "GOTOOLCHAIN", "GOCACHEPROG", "GOTMPDIR", "CC", "CXX", "FC", "GCCGO", "PKG_CONFIG",
		"GIT_CONFIG", "GIT_EXEC_PATH", "GIT_EXTERNAL_DIFF", "GIT_SSH", "GIT_PAGER", "GIT_ASKPASS", "SSH_ASKPASS",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
		return true
	}
	for _, prefix := range []string{"LD_", "DYLD_", "GIT_CONFIG_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return sensitiveEnv(name)
}

func sensitiveEnv(name string) bool {
	name = strings.ToUpper(name)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "AUTH", "COOKIE", "CREDENTIAL", "PRIVATE_KEY"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func ValidateCommandSpec(spec CommandSpec) error {
	if !commandID.MatchString(spec.ID) {
		return errors.New("invalid verification command ID")
	}
	switch spec.Kind {
	case KindTest, KindLint, KindBuild, KindCustom:
	default:
		return fmt.Errorf("verification command %s has an invalid kind. Choose test, lint, build or custom", spec.ID)
	}
	if spec.Source != "" && spec.Source != SourceCLI && spec.Source != SourcePlan {
		return fmt.Errorf("verification command %s has an invalid source", spec.ID)
	}
	if len(spec.Argv) == 0 || strings.TrimSpace(spec.Argv[0]) == "" {
		return errors.New("verification argv requires an executable")
	}
	for _, arg := range spec.Argv {
		if strings.ContainsRune(arg, 0) {
			return errors.New("verification argv contains NUL")
		}
	}
	base := filepath.Base(strings.ReplaceAll(spec.Argv[0], "\\", "/"))
	switch strings.TrimSuffix(strings.ToLower(base), ".exe") {
	case "sh", "bash", "zsh", "dash", "ksh", "csh", "tcsh", "fish", "cmd", "powershell", "pwsh":
		return errors.New("shell interpreter entrypoints are forbidden")
	}
	if runtime.GOOS == "windows" {
		path := spec.Argv[0]
		ext := filepath.Ext(path)
		if (ext != "" && !strings.EqualFold(ext, ".exe")) || (!filepath.IsAbs(path) && !filepath.IsLocal(path)) ||
			strings.Contains(path[len(filepath.VolumeName(path)):], ":") {
			return errors.New("use a native Windows executable for verification")
		}
	}
	if goExecutable(spec.Argv[0]) {
		for i, arg := range spec.Argv[1:] {
			if arg == "--" || arg == "-args" {
				break
			}
			name, value, inline := strings.Cut(goFlag(arg), "=")
			switch name {
			case "exec", "toolexec":
				return errors.New("unsafe Go execution or instrumentation flag")
			case "C":
				if i != 1 || !isGoTest(spec.Argv) {
					return errors.New("place -C immediately after go test")
				}
				dir, _ := leadingChdir(spec.Argv)
				if dir == "" || strings.HasPrefix(dir, "-") || !relativePath(dir) {
					return errors.New("use a relative directory inside the workspace for go test -C")
				}
			}
			if name == "json" && inline && value != "true" {
				return errors.New("keep JSON reporting enabled for go test")
			}
		}
	}
	if spec.Workdir != "" && (!relativePath(spec.Workdir) || filepath.Clean(spec.Workdir) != filepath.FromSlash(spec.Workdir)) {
		return errors.New("verification workdir must be a clean relative path")
	}
	if err := ValidateTimeoutMs(spec.TimeoutMs); err != nil {
		return err
	}
	for name, value := range spec.Env {
		if !envName.MatchString(name) || forbiddenEnv(name) || strings.ContainsRune(value, 0) {
			return fmt.Errorf("verification command %s contains a forbidden environment setting", spec.ID)
		}
	}
	return nil
}

func MergeCommands(cliLocked, planSupplied []CommandSpec) ([]CommandSpec, string, error) {
	var merged []CommandSpec
	ids := make(map[string]bool)
	appendCommands := func(specs []CommandSpec, source CommandSource) error {
		for _, spec := range specs {
			if err := ValidateCommandSpec(spec); err != nil {
				return err
			}
			if spec.Source != "" && spec.Source != source {
				return fmt.Errorf("verification command %s declares the wrong source", spec.ID)
			}
			if ids[spec.ID] {
				return fmt.Errorf("duplicate verification command ID %s", spec.ID)
			}
			ids[spec.ID] = true
			spec = spec.Clone()
			spec.Source = source
			merged = append(merged, spec)
		}
		return nil
	}
	if err := appendCommands(cliLocked, SourceCLI); err != nil {
		return nil, "", err
	}
	if err := appendCommands(planSupplied, SourcePlan); err != nil {
		return nil, "", err
	}
	if len(merged) == 0 {
		return nil, "", ErrMissingCommands
	}
	digest, err := commandSetDigest(merged)
	return merged, digest, err
}

func commandSetDigest(commands []CommandSpec) (string, error) {
	data, err := json.Marshal(commands)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func isGoTest(argv []string) bool {
	return len(argv) >= 2 && goExecutable(argv[0]) && argv[1] == "test"
}

func goFlag(arg string) string {
	if !strings.HasPrefix(arg, "-") {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
}

func leadingChdir(argv []string) (string, int) {
	if len(argv) < 3 {
		return "", 2
	}
	name, value, inline := strings.Cut(goFlag(argv[2]), "=")
	if name != "C" {
		return "", 2
	}
	if inline {
		return value, 3
	}
	if len(argv) < 4 {
		return "", 3
	}
	return argv[3], 4
}

func InstrumentGoTest(argv []string) ([]string, bool) {
	if !isGoTest(argv) {
		return slices.Clone(argv), false
	}
	_, start := leadingChdir(argv)
	hasJSON, hasCount := false, false
	for i := start; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-args" || arg == "--" {
			break
		}
		name, _, inline := strings.Cut(goFlag(arg), "=")
		switch name {
		case "json":
			hasJSON = true
		case "count", "test.count":
			hasCount = true
		case "run", "skip", "bench", "benchtime", "cpu", "list", "parallel", "timeout", "shuffle",
			"covermode", "coverpkg", "coverprofile", "cpuprofile", "memprofile", "blockprofile",
			"trace", "outputdir", "vet", "tags", "mod", "modfile", "overlay":
			if !inline {
				i++
			}
		}
	}
	effective := slices.Clone(argv[:start])
	if !hasJSON {
		effective = append(effective, "-json")
	}
	if !hasCount {
		effective = append(effective, "-count=1")
	}
	return append(effective, argv[start:]...), true
}

func ParseGoTestJSON(stdout []byte) TestStats {
	var stats TestStats
	for line := range bytes.SplitSeq(stdout, []byte{'\n'}) {
		stats.addGoEvent(line)
	}
	stats.normalize()
	return stats
}

func (stats *TestStats) addGoEvent(line []byte) {
	var event struct{ Action, Package, Test, Output string }
	if json.Unmarshal(line, &event) != nil {
		return
	}
	if event.Test == "" {
		if event.Package != "" && event.Action == "output" && strings.Contains(event.Output, "[no test files]") {
			if !slices.Contains(stats.PackagesNoTests, event.Package) {
				stats.PackagesNoTests = append(stats.PackagesNoTests, event.Package)
			}
		}
		return
	}
	switch event.Action {
	case "pass":
		stats.Passed++
		stats.Executed++
	case "fail":
		stats.Failed++
		stats.Executed++
	case "skip":
		stats.Skipped++
		stats.Executed++
		name := event.Package + "/" + event.Test
		if !slices.Contains(stats.SkippedNames, name) {
			stats.SkippedNames = append(stats.SkippedNames, name)
		}
	}
}

func (stats *TestStats) normalize() {
	slices.Sort(stats.SkippedNames)
	slices.Sort(stats.PackagesNoTests)
}

var textSkip = regexp.MustCompile(`(?m)(?:^\s*--- SKIP:.*|^\s*SKIPPED\b.*|\b[1-9][0-9]* skipped\b)`)

func DetectTextSkips(stdout, stderr []byte) []string {
	var skips []string
	for _, stream := range [][]byte{stdout, stderr} {
		for _, match := range textSkip.FindAll(stream, -1) {
			skips = append(skips, strings.TrimSpace(string(match)))
		}
	}
	slices.Sort(skips)
	return slices.Compact(skips)
}
