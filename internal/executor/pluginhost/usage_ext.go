package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// DescribeCapabilities probes the optional capabilities/describe control method
// on a plugin. Legacy plugins returning RPCMethodNotFound yield (nil, false, nil).
func (s *Store) DescribeCapabilities(ctx context.Context, name string, params cepp.DescribeCapabilitiesParams) (*cepp.DescribeCapabilitiesResult, bool, error) {
	if err := params.Validate(); err != nil {
		return nil, false, err
	}
	root, lock, err := s.lockRoot(ctx, hostfs.Shared)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	defer lock.Close()
	installed, err := s.inspect(ctx, root, name)
	if err != nil {
		return nil, false, err
	}
	var result cepp.DescribeCapabilitiesResult
	err = callControl(ctx, installed, "", "", cepp.MethodDescribeCapabilities, params, &result,
		func(_ context.Context, cmd *exec.Cmd) error { return cmd.Start() })
	var rpc *controlRPCError
	if errors.As(err, &rpc) && rpc.code == cepp.RPCMethodNotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := result.Validate(); err != nil {
		return nil, false, err
	}
	return &result, true, nil
}

// FetchUsageDetail calls the optional step-bound usage/detail control method.
// If requireSupported is true (previously negotiated), a missing method returns
// a protocol error rather than silently degrading.
func (s *Store) FetchUsageDetail(ctx context.Context, installed PluginRecord, params cepp.UsageDetailParams, redactor executor.Redactor, requireSupported bool) (*executor.UsageDetail, bool, error) {
	if err := params.Validate(); err != nil {
		return nil, false, err
	}
	var result cepp.UsageDetailResult
	err := callControl(ctx, installed, "", "", cepp.MethodReadUsageDetail, params, &result,
		func(_ context.Context, cmd *exec.Cmd) error { return cmd.Start() })
	var rpc *controlRPCError
	if errors.As(err, &rpc) && rpc.code == cepp.RPCMethodNotFound {
		if requireSupported {
			return nil, false, protocolError("previously negotiated usage/detail method disappeared")
		}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, protocolError("usage/detail failed: " + err.Error())
	}
	if err := result.Validate(); err != nil {
		return nil, false, protocolError("invalid usage/detail response")
	}
	if result.StepID != params.StepID || result.BaseUsage != params.BaseUsage {
		return nil, false, protocolError("usage/detail response does not bind to the executed step and base usage")
	}
	// Reject any leaked secrets in usage metadata or raw_usage.
	rawCheck, _ := json.Marshal(result)
	if redactor.String(string(rawCheck)) != string(rawCheck) {
		return nil, false, protocolError("usage/detail response contained a launch credential")
	}
	return &executor.UsageDetail{
		InputIncludesCached:      result.InputIncludesCached,
		InputIncludesCacheWrite:  result.InputIncludesCacheWrite,
		OutputIncludesReasoning:  result.OutputIncludesReasoning,
		CachedInputTokens:        result.CachedInputTokens,
		CacheWriteTokens:         result.CacheWriteTokens,
		ReasoningTokens:          result.ReasoningTokens,
		ProviderRequests:         result.ProviderRequests,
		ProviderRequestScope:     result.ProviderRequestScope,
		Source:                   result.Source,
		Scope:                    result.Scope,
		SessionID:                result.SessionID,
		Provider:                 result.Provider,
		Model:                    result.Model,
		BillingMode:              result.BillingMode,
		ProviderReportedCost:     result.ProviderReportedCost,
		ProviderReportedCurrency: result.ProviderReportedCurrency,
		RawUsage:                 result.RawUsage,
	}, true, nil
}

// usageDetailRedactor builds a credential-focused redactor for usage/detail
// leak detection so non-secret config entries in dotenv auth files (such as
// provider=deepseek, model=deepseek-flash, or boolean toggles) do not cause
// false-positive rejection while all real secrets and session paths are still
// strictly blocked.
func usageDetailRedactor(auth registry.AuthSelector, launchEnv map[string]string, sessionPaths []string) executor.Redactor {
	var secrets []string
	secrets = append(secrets, sessionPaths...)
	for name, value := range launchEnv {
		if value == "" || (isolation.IsProxyEnvName(name) && isolation.ValidateSafeProxyEnvValue(name, value) == nil) {
			continue
		}
		secrets = append(secrets, value)
	}
	switch auth.Mode {
	case registry.AuthEnvVar:
		if v := os.Getenv(auth.EnvVar); v != "" {
			secrets = append(secrets, v)
		}
	case registry.AuthFile:
		secrets = append(secrets, extractUsageCheckAuthFileSecrets(auth.AuthSource)...)
	}
	return executor.NewRedactorForValues(secrets)
}

func extractUsageCheckAuthFileSecrets(path string) []string {
	if path == "" {
		return nil
	}
	f, err := isolation.OpenNoFollowRegular(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"' || strings.EqualFold(filepath.Ext(path), ".json") {
		all, err := isolation.ExtractSecretValues(path)
		if err != nil {
			return nil
		}
		var out []string
		for _, v := range all {
			if len(v) >= 8 {
				out = append(out, v)
			}
		}
		return out
	}
	var out []string
	_ = isolation.WalkDotEnv(string(trimmed), func(name, value string) error {
		if value == "" {
			return nil
		}
		if (isCredentialKeyName(name) && len(value) >= 4) || len(value) >= 24 {
			out = append(out, value)
		}
		return nil
	})
	return out
}

func isCredentialKeyName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	for _, token := range []string{"KEY", "TOKEN", "SECRET", "PASS", "AUTH", "CRED", "COOKIE", "PRIVATE", "BEARER", "PAT", "SIGNING"} {
		if strings.Contains(upper, token) {
			return true
		}
	}
	return false
}
