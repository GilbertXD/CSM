package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

const policyDir = ".policies"

var errInvalidPolicy = errors.New("untrusted policy description; refresh locally with executors inspect --refresh-policy")
var errStalePolicy = errors.New("policy binding changed; refresh locally with executors inspect --refresh-policy")

func unknownPolicy() registry.PolicyStatus { return registry.PolicyStatus{Status: "unknown"} }
func invalidPolicy() registry.PolicyStatus { return registry.PolicyStatus{Status: "invalid"} }

// Only the hash of the binding goes on disk. In particular, neither the
// configuration nor credential paths are needed for historical summaries.
type policyRecord struct {
	Binding     string                     `json:"binding"`
	State       string                     `json:"state"`
	Description *cepp.DescribePolicyResult `json:"description,omitempty"`
	Checksum    string                     `json:"checksum,omitzero"`
}

func (p policyRecord) digest() string {
	p.Checksum = ""
	data, _ := json.Marshal(p) // validated strings, slices and maps only
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (p policyRecord) status() (registry.PolicyStatus, error) {
	if !validSHA256(p.Binding) || p.Checksum != p.digest() {
		return invalidPolicy(), errInvalidPolicy
	}
	status := registry.PolicyStatus{Status: p.State, Probed: true}
	switch {
	case p.State == "valid" && p.Description != nil && p.Description.Validate() == nil:
		data, _ := json.Marshal(p.Description)
		status.Description = p.Description
		status.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	case p.State == "unknown" && p.Description == nil:
	default:
		return invalidPolicy(), errInvalidPolicy
	}
	return status, nil
}

// Read-only opening never creates a policy directory. The caller holds the
// store lock. Private directories and no-follow file reads match verification.
func openPolicyIndex(root *os.Root, name string, create bool) (*os.Root, error) {
	open := func(parent *os.Root, child string) (*os.Root, error) {
		if create {
			if err := parent.Mkdir(child, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
		}
		return openDir(parent, child, true)
	}
	dir, err := open(root, policyDir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	index, err := open(dir, name)
	if err == nil && create {
		if err = errors.Join(syncDir(dir, "."), syncDir(root, ".")); err != nil {
			index.Close()
			return nil, err
		}
	}
	return index, err
}

func readPolicy(index *os.Root, key string) (registry.PolicyStatus, error) {
	f, err := openRegular(index, key+".json", hostfs.PrivateFile)
	if err != nil {
		return invalidPolicy(), err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxVerificationBytes+1))
	var record policyRecord
	if err != nil || len(data) > maxVerificationBytes || cepp.DecodeObject(data, &record) != nil || (key != "latest" && record.Binding != key) {
		return invalidPolicy(), errInvalidPolicy
	}
	return record.status()
}

func (p *policyRecord) save(index *os.Root) error {
	p.Checksum = p.digest()
	data, err := json.Marshal(p)
	if err != nil || len(data) > maxVerificationBytes {
		return errInvalidPolicy
	}
	if err := writeVerification(index, p.Binding+".json", data); err != nil {
		return err
	}
	// Historical display only. Never apply the latest record to a run.
	return writeVerification(index, "latest.json", data)
}

// LatestPolicy returns historical evidence for a static list, never current readiness.
func (s *Store) LatestPolicy(ctx context.Context, name string) (registry.PolicyStatus, error) {
	if err := s.checkName(name); err != nil {
		return invalidPolicy(), err
	}
	root, lock, err := s.lockRoot(ctx, hostfs.Shared)
	if err != nil {
		return invalidPolicy(), err
	}
	defer root.Close()
	defer lock.Close()
	index, err := openPolicyIndex(root, name, false)
	if errors.Is(err, fs.ErrNotExist) {
		return unknownPolicy(), nil
	}
	if err != nil {
		return invalidPolicy(), errInvalidPolicy
	}
	defer index.Close()
	status, err := readPolicy(index, "latest")
	if errors.Is(err, fs.ErrNotExist) {
		return unknownPolicy(), nil
	}
	if err != nil {
		return invalidPolicy(), errInvalidPolicy
	}
	return status, nil
}

func (e *pluginExecutor) policyDescription(ctx context.Context, config json.RawMessage, auth registry.AuthSelector, cli registry.CLIVersionReport, refresh bool) (registry.PolicyStatus, error) {
	mode := hostfs.Shared
	if refresh {
		mode = hostfs.Exclusive
	}
	root, lock, err := e.store.lockRoot(ctx, mode)
	if err != nil {
		return invalidPolicy(), err
	}
	defer root.Close()
	defer lock.Close()
	installed, err := e.store.inspect(ctx, root, e.Name())
	if err != nil || installed.ManifestSHA256 != e.record.ManifestSHA256 || installed.EntryPath != e.record.EntryPath {
		return invalidPolicy(), ErrPluginChanged
	}
	index, err := openPolicyIndex(root, e.Name(), refresh)
	if !refresh && errors.Is(err, fs.ErrNotExist) {
		return unknownPolicy(), nil
	}
	if err != nil {
		return invalidPolicy(), errInvalidPolicy
	}
	defer index.Close()
	reg := e.store.Registration(installed)
	binding, err := NewVerificationBinding(*reg.Plugin, cli, config, auth)
	if err != nil {
		return invalidPolicy(), err
	}
	key := strings.TrimSuffix(binding.key(), ".json")
	previous, readErr := readPolicy(index, key)
	if !refresh {
		if errors.Is(readErr, fs.ErrNotExist) {
			latest, err := readPolicy(index, "latest")
			if errors.Is(err, fs.ErrNotExist) || (err == nil && latest.Status == "unknown") {
				return unknownPolicy(), nil
			}
			return registry.PolicyStatus{Status: "stale"}, errStalePolicy
		}
		if readErr != nil {
			return invalidPolicy(), errInvalidPolicy
		}
		return previous, nil
	}

	params := cepp.DescribePolicyParams{Config: config, AuthMode: auth.Mode, CLIVersion: cli.Normalized}
	if !cli.ProbeOK || !filepath.IsAbs(cli.BinaryPath) || !validSHA256(cli.BinarySHA256) || params.Validate() != nil {
		return invalidPolicy(), errors.New("policy refresh requires a successful local CLI version probe and resolved authentication mode")
	}
	// A failed or interrupted refresh must never silently reactivate an old
	// rule. Mark an already-declared binding unusable before calling the peer.
	record := policyRecord{Binding: key, State: "invalid"}
	known := !errors.Is(readErr, fs.ErrNotExist) && previous.Status != "unknown"
	if known {
		if err := record.save(index); err != nil {
			return invalidPolicy(), errInvalidPolicy
		}
	}
	var result cepp.DescribePolicyResult
	// The store is locked exclusively through publication, as for handshake
	// during installation. Do not recurse into the shared start lock.
	err = callControl(ctx, installed, "", "", cepp.MethodDescribePolicy, params, &result,
		func(_ context.Context, cmd *exec.Cmd) error { return cmd.Start() })
	var rpc *controlRPCError
	switch {
	case errors.As(err, &rpc) && rpc.code == cepp.RPCMethodNotFound && !known:
		record.State = "unknown"
	case err != nil:
		return invalidPolicy(), fmt.Errorf("policy/describe failed: %w", err)
	case result.Validate() != nil:
		return invalidPolicy(), errInvalidPolicy
	default:
		redactor, err := optionalAuthRedactor(auth)
		if err != nil {
			return invalidPolicy(), errInvalidPolicy
		}
		// Only IDs are free-form. Reject a credential echo instead of caching a
		// redacted model identifier that would mean something else on execution.
		check := func(r cepp.PolicyRule) bool {
			for _, value := range r.Values {
				if redactor.String(value) != value {
					return false
				}
			}
			return true
		}
		if !check(result.Model) || !check(result.Effort) {
			return invalidPolicy(), errInvalidPolicy
		}
		for _, rule := range result.EffortByModel {
			if !check(rule) {
				return invalidPolicy(), errInvalidPolicy
			}
		}
		record.State = "valid"
		record.Description = &result
	}
	if err := ctx.Err(); err != nil {
		return invalidPolicy(), err
	}
	if err := record.save(index); err != nil {
		return invalidPolicy(), errInvalidPolicy
	}
	return record.status()
}
