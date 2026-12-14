package pluginhost

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// This restriction applies to the CEPP entry and descendants, including
// control calls made before verification. It is not a workspace sandbox.
func pluginCommand(path string, protected []string) (*exec.Cmd, error) {
	return guardedCommand(path, protected, nil)
}

// The host builds the policy from verified execution directories. No plugin
// may supply a sandbox profile, an arbitrary network rule or a writable path.
type hostScope struct {
	writes    []string
	workspace string
	network   bool
	proxyEnv  map[string]string
}

func (m PluginRecord) executionScope(req executor.ExecuteRequest) *hostScope {
	if m.Manifest.EffectiveSandboxOwner() != cepp.SandboxHost {
		return nil
	}
	scope := &hostScope{writes: []string{req.Dirs.SessionDataDir, req.Dirs.StepArtifactDir}, network: req.Policy.NetworkAccess, proxyEnv: req.Policy.Env}
	if !req.Policy.HostReadOnly && m.Manifest.SecurityDefaults.SandboxMode == "workspace-write" {
		scope.writes = append(scope.writes, req.Workspace)
		scope.workspace = req.Workspace
	}
	return scope
}

func (s hostScope) restrictions() ([]string, string, error) {
	var args []string
	rules := `(deny file-write*)(allow file-write* (literal "/dev/null"))`
	for i, dir := range s.writes {
		if !filepath.IsAbs(dir) {
			return nil, "", errors.New("host sandbox needs absolute directories")
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || real == "/" {
			return nil, "", errors.New("cannot confine host sandbox path")
		}
		key := fmt.Sprintf("CSM_WRITE_%d", i)
		args = append(args, "-D", key+"="+real)
		rules += `(allow file-write* (subpath (param "` + key + `")))`
		if dir == s.workspace {
			for j, name := range []string{".git", ".codex", ".agents"} {
				key := fmt.Sprintf("CSM_METADATA_%d", j)
				args = append(args, "-D", key+"="+filepath.Join(real, name))
				rules += `(deny file-write* (subpath (param "` + key + `")))`
			}
		}
	}
	if !s.network {
		rules += "(deny network*)"
		seen := map[uint64]bool{}
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			raw := s.proxyEnv[key]
			if raw == "" {
				continue
			}
			u, err := url.Parse(raw)
			if err != nil || u.User != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
				return nil, "", errors.New("host sandbox requires a loopback proxy")
			}
			port, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || port == 0 {
				return nil, "", errors.New("host sandbox requires an explicit proxy port")
			}
			if !seen[port] {
				rules += fmt.Sprintf(`(allow network-outbound (remote ip "localhost:%d"))`, port)
				seen[port] = true
			}
		}
	}
	return args, rules, nil
}

func guardedCommand(path string, protected []string, scope *hostScope) (*exec.Cmd, error) {
	return homeProtection{protected: protected}.command(path, scope)
}

// Preserve the preexisting mandatory guard independently of all manifests.
const mandatoryHomePath = "~/.codex"

type homeProtection struct {
	protected        []string
	verificationHome string
	// Only execute/run can exempt authorized native state. A narrower host
	// sandbox never acquires an additional writable directory.
	refresh []string
}

func (e *pluginExecutor) executionProtection() homeProtection {
	m := e.record.Manifest
	p := homeProtection{protected: m.EnvironmentContract.ProtectedHostPaths, verificationHome: e.opts.VerificationHome}
	if e.opts.Auth.AllowNativeAuthRefresh && m.AuthContract.SupportsNativeAuthRefresh && m.EffectiveSandboxOwner() != cepp.SandboxHost {
		p.refresh = m.EnvironmentContract.AuthStatePaths
	}
	return p
}

func (p homeProtection) command(path string, scope *hostScope) (*exec.Cmd, error) {
	if runtime.GOOS != "darwin" {
		if scope != nil {
			return nil, errors.New("host sandbox unavailable on this platform")
		}
		for _, decl := range p.protected {
			if decl == mandatoryHomePath || strings.HasPrefix(decl, mandatoryHomePath+"/") {
				return nil, errors.New("this platform lacks the required read-only Codex home enforcement")
			}
		}
		return exec.Command(path), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	account, err := user.Current()
	if err != nil {
		return nil, err
	}
	var args []string
	profile := "(version 1)(allow default)"
	if scope != nil {
		flags, rules, err := scope.restrictions()
		if err != nil {
			return nil, err
		}
		args = append(args, flags...)
		profile += rules
	}
	var homes []string
	for _, dir := range []string{home, account.HomeDir, p.verificationHome} {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			return nil, errors.New("cannot secure a relative home directory")
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
		if slices.Contains(homes, real) {
			continue
		}
		homes = append(homes, real)
		var refresh []string
		if dir == home {
			refresh = p.refresh
		}
		for _, decl := range append(slices.Clone(p.protected), mandatoryHomePath) {
			exemptions := refresh
			if decl == mandatoryHomePath {
				exemptions = nil
			}
			rules, err := protectedRules(real, decl, exemptions, &args)
			if err != nil {
				return nil, err
			}
			profile += rules
		}
	}
	return exec.Command("/usr/bin/sandbox-exec", append(args, "-p", profile, path)...), nil
}

// Exemptions only narrow this denial. They never create an allow rule that
// could override a higher-priority Host restriction or another declaration.
func protectedRules(home, decl string, refresh []string, args *[]string) (string, error) {
	base, err := isolation.ExpandProtectedHostPath(home, decl)
	if err != nil {
		return "", err
	}
	target, err := isolation.ResolvePath(base)
	if err != nil {
		return "", errors.New("cannot resolve a protected home path")
	}
	subpath := func(path string) string {
		key := fmt.Sprintf("CSM_PROTECTED_%d", len(*args))
		*args = append(*args, "-D", key+"="+path)
		return `(subpath (param "` + key + `"))`
	}
	var rules strings.Builder
	for _, root := range slices.Compact([]string{base, target}) {
		filter := subpath(root)
		for _, auth := range refresh {
			if auth != decl && !strings.HasPrefix(auth, decl+"/") {
				continue
			}
			sub := strings.TrimPrefix(auth, decl)
			// Symlinks below this root could redirect a refresh to other data.
			resolved, err := isolation.ResolvePath(target + sub)
			if err != nil || resolved != target+sub {
				return "", errors.New("cannot safely authorize native authentication refresh")
			}
			filter = `(require-all ` + filter + ` (require-not ` + subpath(root+sub) + `))`
		}
		rules.WriteString(`(deny file-write* ` + filter + `)`)
	}
	return rules.String(), nil
}

// CheckSandboxComposition checks whether the required OS restrictions can coexist.
// Legacy native plugins have no backend-specific readiness contract.
// Newly declared native plugins probe their own backend during readiness.
func (record PluginRecord) CheckSandboxComposition() error {
	m := record.Manifest
	if m.EffectiveSandboxOwner() == cepp.SandboxHost && runtime.GOOS != "darwin" {
		return errors.New("this host cannot enforce the required sandbox")
	}
	if runtime.GOOS != "darwin" || m.Simulated || m.EffectiveSandboxOwner() != cepp.SandboxNative || m.EnvironmentContract.SandboxOwner != "" {
		return nil
	}
	cmd, err := pluginCommand("/usr/bin/sandbox-exec", m.EnvironmentContract.ProtectedHostPaths)
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, "-p", "(version 1)(allow default)", "/usr/bin/true")
	cmd.Env = minimalEnv("")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("macOS cannot start the legacy native command sandbox inside the read-only home guard (%w). No model request was sent", err)
	}
	return nil
}
