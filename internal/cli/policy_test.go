package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestPolicySelection(t *testing.T) {
	a := cepp.DescribePolicyResult{Model: cepp.PolicyRule{Mode: "fixed", Values: []string{"alpha"}}, Effort: cepp.PolicyRule{Mode: "unsupported", Values: []string{}}, EffortByModel: map[string]cepp.PolicyRule{}, Source: "adapter"}
	b := cepp.DescribePolicyResult{Model: cepp.PolicyRule{Mode: "enum", Values: []string{"fast", "slow"}}, Effort: cepp.PolicyRule{Mode: "enum", Values: []string{"high"}}, EffortByModel: map[string]cepp.PolicyRule{"fast": {Mode: "enum", Values: []string{"low"}}}, Source: "adapter"}
	for _, tc := range []struct {
		name                                      string
		d                                         *cepp.DescribePolicyResult
		model, instance, flag, effort, src, block string
	}{
		{"fixed", &a, "", "", "", "", "omitted", ""},
		{"same", &a, "alpha", "", "", "", "omitted", ""},
		{"flag", &a, "", "", "high", "", "", "effort"},
		{"instance", &a, "", "high", "", "", "", "effort"},
		{"clear", &a, "", "high", "-", "", "flag", ""},
		{"wrong model", &a, "beta", "", "", "", "", "model"},
		{"override", &b, "fast", "", "low", "low", "flag", ""},
		{"per model", &b, "fast", "", "", "", "omitted", ""},
		{"invalid combination", &b, "fast", "", "high", "", "", "effort"},
		{"default rule", &b, "slow", "", "", "high", "global.default_effort", ""},
		{"legacy", nil, "unknown", "", "", "high", "global.default_effort", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			work, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
			t.Setenv("CSM_STATE_DIR", state)
			t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_effort":"high","default_model":"`+tc.model+`"}`))
			reg := dummyRegistration(t)
			if tc.d != nil {
				reg.PolicyDescription = func(_ context.Context, _ json.RawMessage, _ registry.AuthSelector, _ registry.CLIVersionReport, refresh bool) (registry.PolicyStatus, error) {
					if refresh {
						t.Fatal("implicit refresh")
					}
					return registry.PolicyStatus{Status: "valid", Description: tc.d}, nil
				}
			}
			checks := 0
			old := reg.Check
			reg.Check = func(ctx context.Context, r registry.CheckRequest) registry.ReadinessReport {
				if r.ConfigError == nil {
					checks++
					if r.Policy.Effort != tc.effort {
						t.Errorf("readiness effort=%q", r.Policy.Effort)
					}
				}
				return old(ctx, r)
			}
			obs := new(observedBuilder)
			reg.Build = func(json.RawMessage, registry.BuildOptions) (executor.Executor, error) { return obs, nil }
			regs := registry.New()
			if err := regs.Register(reg); err != nil {
				t.Fatal(err)
			}
			call := func(args ...string) map[string]any {
				t.Helper()
				var out, errout bytes.Buffer
				code := RunWithRegistry(t.Context(), regs, args, &out, &errout)
				var result map[string]any
				if json.Unmarshal(out.Bytes(), &result) != nil || ((args[1] == "create" || tc.block == "") != (code == 0)) {
					t.Fatalf("%v exit=%d %s %s", args, code, &out, &errout)
				}
				if args[1] == "create" {
					return result
				}
				if tc.block != "" {
					if !bytes.Contains(out.Bytes(), []byte(`"field":"`+tc.block+`"`)) {
						t.Fatalf("missing blocker: %s", &out)
					}
				} else {
					got := result["effective"].(map[string]any)["effort"].(map[string]any)
					if got["source"] != tc.src || got["value"] != tc.effort {
						t.Errorf("effective=%v", got)
					}
					if tc.src == "omitted" && result["warnings"] == nil {
						t.Error("silent omission")
					}
				}
				return result
			}
			call("instances", "create", "--executor=dummy", "--name=fixture", "--effort="+tc.instance)
			run := []string{"run", "--task", "test", "--builder-instance=fixture", "--workspace", work}
			check := []string{"instances", "check", "fixture"}
			if tc.flag != "" {
				v := tc.flag
				if v == "-" {
					v = ""
				}
				run = append(run, "--builder-effort="+v)
				check = append(check, "--effort="+v)
			}
			call(check...)
			call(append(run, "--dry-run")...)
			if len(obs.executed)+len(obs.preflight) != 0 {
				t.Fatal("preview executed")
			}
			assertWorktreeFixtureAbsent(t, state)
			call(run...)
			if tc.block != "" {
				if len(obs.executed) != 0 || checks != 0 {
					t.Fatal("conflict reached executor")
				}
				if _, err := os.Stat(state); !os.IsNotExist(err) {
					t.Fatal("state created on conflict")
				}
			} else if checks != 3 || len(obs.executed) != 1 || obs.executed[0].Effort != tc.effort || obs.executed[0].Model != tc.model {
				t.Fatalf("checks=%d, calls=%v", checks, obs.executed)
			}
		})
	}
}

func TestExecutorConfigCannotOverridePolicy(t *testing.T) {
	reg := dummyRegistration(t)
	// A permissive third-party validator must not create another policy channel.
	reg.ValidateConfig = func(raw json.RawMessage) (json.RawMessage, error) { return raw, nil }
	for _, name := range []string{"model", "effort"} {
		raw := json.RawMessage(`{"` + name + `":"private-input"}`)
		for _, global := range []bool{true, false} {
			cfg := runtimeConfig{}
			local := raw
			if global {
				cfg.Executors = map[string]json.RawMessage{reg.Name: raw}
				local = nil
			}
			if _, err := cfg.executorConfig(reg, local, nil); err == nil || !bytes.Contains([]byte(err.Error()), []byte(name)) || bytes.Contains([]byte(err.Error()), []byte("private-input")) {
				t.Errorf("%s global=%v: %v", name, global, err)
			}
		}
	}
}
