package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Byte-exact stdout of refplugin built at c9ad429, with policy/describe and ID 1.
func TestControlMalformedLegacyReply(t *testing.T) {
	old, err := os.ReadFile("testdata/policy-c9ad429.jsonl")
	must(t, err)
	for _, tc := range []struct{ name, wire string }{
		{"second frame", string(old) + string(old)},
		{"not terminated", strings.TrimSuffix(string(old), "\n")},
		{"wrong ID", strings.Replace(string(old), `"id":1`, `"id":2`, 1)},
		{"mixed", strings.Replace(string(old), `"error":`, `"result":{},"error":`, 1)},
		{"malformed error", strings.Replace(string(old), `"message":`, `"extra":0,"message":`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, err := os.CreateTemp(t.TempDir(), "request")
			must(t, err)
			err = exchangeControl(in, strings.NewReader(tc.wire), []byte("{}\n"), cepp.MethodDescribePolicy, nil)
			var rpc *controlRPCError
			if err == nil || errors.As(err, &rpc) {
				t.Fatalf("trusted malformed method-not-found frame: %v", err)
			}
		})
	}
}

func policyProbe(t *testing.T) registry.CLIVersionReport {
	t.Helper()
	path, digest, err := targetIdentity(t.Context(), "/bin/sh")
	must(t, err)
	return registry.CLIVersionReport{BinaryPath: path, BinarySHA256: digest, ProbeOK: true, Normalized: "1.0.0", Raw: "fixture 1.0.0", Status: registry.CompatibilityVerified}
}

func TestDescribePolicyCompatibility(t *testing.T) {
	old, err := os.ReadFile("testdata/policy-c9ad429.jsonl")
	must(t, err)
	probe := policyProbe(t)
	auth := registry.AuthSelector{Mode: registry.AuthNone}
	for _, tc := range []struct {
		name, reply, after string
		ok                 bool
	}{
		{"c9ad429", string(old), "", true},
		{"nonzero", string(old), "exit 4", false},
		{"trailing output", string(old), "echo extra", false},
		{"stalled after EOF", string(old), "exec 1>&-; /bin/sleep 4", false},
		{"garbled", "bad\n", "", false},
		{"untrusted error", strings.ReplaceAll(strings.ReplaceAll(string(old), "-32601", "-32603"), "Method not found.", "sensitive"), "", false},
		{"missing result members", `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n", "", false},
		{"oversize", "", `/usr/bin/yes x | /usr/bin/head -n 270000 | /usr/bin/tr -d '\n'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, s := installHostFixture(t, hostFixtureMetadata(), "*policy/describe*) printf %s "+shellQuote(tc.reply)+"\n"+tc.after+"\n;;\n")
			before, err := reg.PolicyDescription(t.Context(), reg.DefaultConfig(), auth, probe, false)
			must(t, err)
			if before.Status != "unknown" || before.Probed {
				t.Fatalf("unregistered: %+v", before)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			status, err := reg.PolicyDescription(ctx, reg.DefaultConfig(), auth, probe, true)
			if tc.ok {
				must(t, err)
				if status.Status != "unknown" || !status.Probed || status.Description != nil {
					t.Fatalf("expected legacy response: %+v", status)
				}
			} else if err == nil || strings.Contains(err.Error(), "sensitive") || status.Status != "invalid" {
				t.Fatalf("untrusted response: %+v %v", status, err)
			}
			// A failed explicit probe against an unregistered third-party plugin
			// must not poison its legacy path.
			cached, err := reg.PolicyDescription(t.Context(), reg.DefaultConfig(), auth, probe, false)
			must(t, err)
			if cached.Status != "unknown" || cached.Probed != tc.ok {
				t.Fatalf("legacy path: %+v", cached)
			}
			assertMissing(t, filepath.Join(s.Dir(), verificationDir))
		})
	}
}

func TestPolicyDescriptionCacheBinding(t *testing.T) {
	dir := t.TempDir()
	marker, fail := filepath.Join(dir, "requests"), filepath.Join(dir, "fail")
	d := cepp.DescribePolicyResult{
		Model:         cepp.PolicyRule{Mode: "enum", Values: []string{"first", "second"}},
		Effort:        cepp.PolicyRule{Mode: "unsupported", Values: []string{}},
		EffortByModel: map[string]cepp.PolicyRule{"second": {Mode: "enum", Values: []string{"small", "large"}}},
		Source:        "adapter",
	}
	old, err := os.ReadFile("testdata/policy-c9ad429.jsonl")
	must(t, err)
	before := "echo \"$request\" >> " + shellQuote(marker) + "\n" +
		"test -z \"$CEPP_TEST_TOKEN\" || exit 15\n" +
		"if test -f " + shellQuote(fail) + "; then printf %s " + shellQuote(string(old)) + "; exit 0; fi\n"
	meta := hostFixtureMetadata()
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthEnvVar}}
	reg, s := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodDescribePolicy, d, before))
	ctx := t.Context()
	probe := policyProbe(t)
	auth := registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "CEPP_TEST_TOKEN"}
	const token = "synthetic-credential"
	t.Setenv(auth.EnvVar, token)
	cfg := json.RawMessage(`{"config_name":"private-config","number":1234567890123456789}`)
	get := func(refresh bool) registry.PolicyStatus {
		t.Helper()
		p, err := reg.PolicyDescription(ctx, cfg, auth, probe, refresh)
		must(t, err)
		return p
	}
	if p := get(false); p.Status != "unknown" || p.Probed {
		t.Fatalf("unexpected unregistered status: %+v", p)
	}
	assertMissing(t, marker)
	assertMissing(t, filepath.Join(s.Dir(), policyDir))
	p := get(true)
	if !p.Probed || p.Status != "valid" || p.Description == nil || !validSHA256(p.SHA256) || !p.Description.EffortFor("second").Accepts("small") {
		t.Fatalf("bad refresh: %+v", p)
	}
	cfg = json.RawMessage(`{ "number": 1234567890123456789, "config_name":"private-config" }`)
	t.Setenv(auth.EnvVar, "rotated-credential")
	if got := get(false); got.SHA256 != p.SHA256 {
		t.Fatal("equivalent config or rotated token changed binding")
	}
	last, err := s.LatestPolicy(ctx, reg.Name)
	must(t, err)
	if last.SHA256 != p.SHA256 {
		t.Fatalf("latest: %+v", last)
	}
	changed := probe
	changed.BinarySHA256 = strings.Repeat("b", 64)
	moved := probe
	moved.BinaryPath += "-moved"
	updated := probe
	updated.Normalized = "1.1.0"
	for _, test := range []struct {
		config   json.RawMessage
		selector registry.AuthSelector
		version  registry.CLIVersionReport
	}{
		{json.RawMessage("{}"), auth, probe},
		{cfg, registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "OTHER_TOKEN"}, probe},
		{cfg, auth, changed}, {cfg, auth, moved}, {cfg, auth, updated},
	} {
		status, err := reg.PolicyDescription(ctx, test.config, test.selector, test.version, false)
		if !errors.Is(err, errStalePolicy) || status.Status != "stale" || status.Description != nil {
			t.Fatalf("stale binding: %+v %v", status, err)
		}
	}
	raw, err := os.ReadFile(marker)
	must(t, err)
	if strings.Count(string(raw), "\n") != 1 || strings.Contains(string(raw), token) || strings.Contains(string(raw), auth.EnvVar) {
		t.Fatal("unexpected control traffic or credential disclosure")
	}
	msg, err := cepp.DecodeFrame([]byte(strings.TrimSpace(string(raw))), "")
	must(t, err)
	var sent cepp.DescribePolicyParams
	must(t, cepp.DecodeObject(msg.Params, &sent))
	if sent.AuthMode != auth.Mode || sent.CLIVersion != probe.Normalized || !strings.Contains(string(sent.Config), "private-config") {
		t.Fatal("wrong policy inputs")
	}
	binding, err := NewVerificationBinding(*reg.Plugin, probe, cfg, auth)
	must(t, err)
	file := filepath.Join(s.Dir(), policyDir, reg.Name, binding.key())
	record, err := os.ReadFile(file)
	must(t, err)
	for _, secret := range []string{token, auth.EnvVar, "private-config", probe.BinaryPath} {
		if strings.Contains(string(record), secret) {
			t.Fatal("raw private binding data persisted")
		}
	}
	// Register a second binding and verify the earlier one is still usable.
	_, err = reg.PolicyDescription(ctx, json.RawMessage("{}"), auth, probe, true)
	must(t, err)
	if got := get(false); got.SHA256 != p.SHA256 {
		t.Fatal("second binding evicted first")
	}
	bad := strings.ReplaceAll(string(record), "small", "tiny")
	must(t, os.WriteFile(file, []byte(bad), 0600))
	checkInvalid := func(refresh bool) {
		t.Helper()
		status, err := reg.PolicyDescription(ctx, cfg, auth, probe, refresh)
		if err == nil || status.Status != "invalid" || status.Description != nil {
			t.Fatalf("invalid cache trusted: %+v %v", status, err)
		}
	}
	checkInvalid(false)
	get(true)
	// A formerly known adapter cannot silently downgrade after a refresh.
	must(t, os.WriteFile(fail, nil, 0600))
	checkInvalid(true)
	checkInvalid(false)
	must(t, os.Remove(fail))
	get(true)
	must(t, os.Chmod(file, 0644))
	checkInvalid(false)
	must(t, os.Remove(file))
	must(t, os.Symlink(marker, file))
	checkInvalid(false)
	assertMissing(t, filepath.Join(s.Dir(), verificationDir))
}
