package cepp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMethodRoundTrips(t *testing.T) {
	config := json.RawMessage(`{"precise":9007199254740993,"exponent":1e999999,"integer":1.25e2}`)
	policy := Policy{TimeoutMs: 9000, IdleTimeoutMs: 1250, Model: "example", MaxStderrBytes: 4096}
	auth := AuthSelector{Mode: AuthEnvVar, EnvVar: "FIXTURE_TOKEN"}
	authModes := []AuthMode{AuthNone, AuthNativeAmbient, AuthFile, AuthEnvVar, AuthIsolatedLogin}
	prerequisites := AuthPrerequisites{
		ResolvedMode: AuthEnvVar, SupportedModes: authModes, IsolationCompatible: true,
		LocalPrerequisitesMet: true, EnvVarName: "FIXTURE_TOKEN", EnvAPIKeySet: true,
	}
	metadata := PluginMetadata{
		ProtocolVersion: ProtocolVersion, Name: "sample", PluginVersion: "1.0.0", Summary: "Example adapter",
		Capabilities: Capabilities{SystemInstruction: true, ManagedRules: true, ManagedSkills: true, OutputSchema: true, StreamingEvents: true},
		AuthContract: AuthContract{
			SupportedModes: authModes, DefaultMode: AuthEnvVar, SupportsNativeAuthRefresh: true,
			DefaultEnvVars: []string{"FIXTURE_TOKEN", "FIXTURE_BACKUP_TOKEN"}, DefaultAuthFileHint: "~/.sample/auth.json",
			IsolatedLoginCommand: "sample login --home {{auth_home}}",
		},
		EnvironmentContract: EnvironmentContract{
			StandardProfile: StandardEnvironmentProfile, Mechanism: IsolationHybrid, PreservesNativeTools: true,
			ProtectedHostPaths: []string{"~/.sample"}, AuthStatePaths: []string{"~/.sample/auth.json"},
			ConfigRedirectEnvVars: []string{"SAMPLE_HOME"}, Notes: []string{"Uses a separate configuration directory."},
		},
		SecurityDefaults: SecurityBoundary{NativeSandboxEnforced: true, SandboxMode: "workspace", Notes: []string{"fixture"}},
		VersionSupport:   VersionSupport{VerifiedVersions: []string{"2.1.0"}, MinVersion: "2.0.0"},
		ConfigSchema:     map[string]string{"precise": "number"}, DefaultConfig: config,
		UnsupportedPolicies: []string{"managed MCP"},
	}
	version := ProbeVersionResult{ProbeOK: true, BinaryPath: "/bin/target", BinarySHA256: strings.Repeat("a", 64), Raw: "target 2.1.0", Normalized: "2.1.0"}
	resources := ManagedResources{
		InstructionsFile: "/state/instructions.md", InstructionsDigest: strings.Repeat("a", 64),
		RulesDir: "/state/rules", RuleDigests: map[string]string{"check.md": strings.Repeat("b", 64)},
		SkillsDir: "/state/skills", SkillDigests: map[string]string{"sample/SKILL.md": strings.Repeat("c", 64)},
		MCPFile: "/state/mcp.json", MCPDigest: strings.Repeat("d", 64), MCPEnabled: true, MCPServerNames: []string{"fixture"},
	}
	roundTripRequest(t, MethodHandshake, HandshakeParams{ProtocolVersion: ProtocolVersion})
	roundTripResult(t, MethodHandshake, metadata)
	roundTripRequest(t, MethodValidateConfig, ConfigParams{Config: config})
	roundTripResult(t, MethodValidateConfig, ValidateConfigResult{Config: config})
	roundTripResult(t, MethodValidateConfig, ValidateConfigResult{
		Config: json.RawMessage("null"), Error: &ErrorDetail{Outcome: OutcomeFailed, FailureKind: FailureEnvError, Message: "invalid config"},
	})
	roundTripRequest(t, MethodInspectLocal, InspectLocalParams{Config: config, Auth: auth})
	roundTripResult(t, MethodInspectLocal, InspectLocalResult{
		Binary: BinaryInfo{Available: true, ResolvedPath: "/bin/target", Source: "config"}, EffectiveConfig: config,
		AuthPrerequisites: prerequisites,
	})
	roundTripRequest(t, MethodProbeVersion, ConfigParams{Config: config})
	roundTripResult(t, MethodProbeVersion, version)
	roundTripRequest(t, MethodCheckReadiness, CheckReadinessParams{
		Config: config, Auth: auth, TimeoutMs: 2300, Workspace: "/workspace", Policy: policy, Resources: resources, Preflight: new(false),
	})
	roundTripResult(t, MethodCheckReadiness, CheckReadinessResult{
		OK: true, AuthPrerequisites: prerequisites, Checks: []ReadinessCheck{{Name: "config", OK: true, Message: "valid"}}, CLIVersion: &version,
	})
	roundTripRequest(t, MethodPrepareRun, PrepareRunParams{Config: config, InstanceName: "test", Auth: auth})
	roundTripResult(t, MethodPrepareRun, PrepareRunResult{Config: config, InstanceName: "test", Auth: auth, DefaultIdleTimeoutMs: 2500})
	roundTripRequest(t, MethodPreflight, PreflightParams{Config: config, Auth: auth, Workspace: "/workspace", Policy: policy})
	roundTripResult(t, MethodPreflight, PreflightResult{})
	roundTripRequest(t, MethodVerifyFixtures, VerifyFixturesParams{
		SyntheticHome: "/synthetic", CanaryToken: "fixture-canary", SideEffectDir: "/synthetic/effects", Mode: "offline",
	})
	roundTripResult(t, MethodVerifyFixtures, VerifyFixturesResult{
		CanaryFiles: []CanaryFileSpec{{Path: "/synthetic/.sample/config", Content: "fixture-canary"}},
		SideEffectProbes: []SideEffectProbeSpec{{
			Path: "/synthetic/.sample/hook", Content: "#!/bin/sh\ntouch /synthetic/effects/hook-ran\n",
		}},
		NativeToolPrompt: "Read and update the scratch workspace file.",
	})
	roundTripRequest(t, MethodExecuteRun, ExecuteRunParams{
		Config: config, Auth: auth, StepID: "step-001", Workspace: "/workspace", Prompt: "multiline\nprompt",
		Dirs: ExecutionDirs{StepArtifactDir: "/state/step"}, Policy: policy, Resources: resources,
		Session: SessionRef{Action: SessionNew, EnvID: "env-001"}, SystemInstruction: "system instruction",
		OutputSchema:        json.RawMessage(`{"enum":[9007199254740993,1e999999,1.25e2]}`),
		RequireOutputSchema: true, LaunchEnv: map[string]string{"FIXTURE_TOKEN": "synthetic-fixture"},
	})
	result := ExecuteRunResult{
		OK: new(true), ErrorDetail: ErrorDetail{Outcome: OutcomeCompleted, FailureKind: FailureNone},
		Output:   &AgentOutput{Text: "done", Structured: config},
		Reported: &ExecutionReport{TargetExitCode: new(int64(0)), DurationMs: 1000, Usage: Usage{Known: true, TotalTokens: 45}},
	}
	roundTripResult(t, MethodExecuteRun, result)
	result.Output.Structured = json.RawMessage("null")
	roundTripResult(t, MethodExecuteRun, result)
	result.Output = nil
	result.OK = new(false)
	result.ErrorDetail = ErrorDetail{Outcome: OutcomeFailed, FailureKind: FailureEnvError, Message: "unavailable", Retryable: true}
	result.Reported.TargetExitCode = nil
	roundTripResult(t, MethodExecuteRun, result)
	roundTripNotification(t, MethodExecuteEvent, ExecuteEventParams{
		Timestamp: Timestamp{time.Date(2026, 3, 2, 10, 4, 5, 123456789, time.UTC)},
		Kind:      EventToolActivity, EffectiveProgress: true, Message: "tool\nactivity", RawType: "example/tool",
	})
	roundTripNotification(t, MethodExecuteCancel, ExecuteCancelParams{StepID: "step-001", Reason: CancelIdleTimeout})
}

func TestV2AuthWireBoundary(t *testing.T) {
	if ProtocolVersion != "cepp/v2" {
		t.Fatalf("protocol version = %q", ProtocolVersion)
	}
	if err := (HandshakeParams{ProtocolVersion: ProtocolVersion}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"", "cepp/v1", "cepp/v3"} {
		if err := (HandshakeParams{ProtocolVersion: version}).Validate(); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Errorf("handshake version %q = %v", version, err)
		}
	}
	for _, auth := range []AuthSelector{
		{Mode: AuthNone},
		{Mode: AuthNativeAmbient, AllowNativeAuthRefresh: true},
		{Mode: AuthFile, AuthSource: "/fixtures/auth.json"},
		{Mode: AuthEnvVar, EnvVar: "FIXTURE_KEY"},
		{Mode: AuthIsolatedLogin, AuthHome: "/isolated/auth", AllowNativeAuthRefresh: true},
	} {
		if !auth.Mode.Valid() {
			t.Fatalf("invalid auth mode %q", auth.Mode)
		}
		roundTripRequest(t, MethodPrepareRun, PrepareRunParams{Config: json.RawMessage(`{}`), Auth: auth})
	}
	if AuthMode("").Valid() || AuthMode("ambient").Valid() || IsolationMechanism("isolated").Valid() {
		t.Fatal("an undeclared enum value was accepted")
	}
	var auth AuthSelector
	if err := DecodeObject([]byte(`{"mode":"native_ambient"}`), &auth); err != nil || auth.AllowNativeAuthRefresh {
		t.Fatalf("absent refresh authorization = %+v, %v", auth, err)
	}
	var readiness CheckReadinessResult
	if err := DecodeObject([]byte(`{"ok":true,"live_auth_verified":true}`), &readiness); !errors.Is(err, ErrInvalidBody) {
		t.Fatalf("plugin live verification claim was accepted: %v", err)
	}
	if err := DecodeObject([]byte(`{"ok":true,"auth_prerequisites":{"live_auth_verified":true}}`), &readiness); !errors.Is(err, ErrInvalidBody) {
		t.Fatalf("plugin live verification claim in prerequisites was accepted: %v", err)
	}
}

func roundTripRequest[T any](t *testing.T, method Method, params T) {
	t.Helper()
	frame, err := EncodeRequest(7, method, params)
	if err != nil {
		t.Fatalf("encode %s request: %v", method, err)
	}
	m, err := NewReader(bytes.NewReader(frame)).Read("")
	if err != nil || m.ID != 7 || m.Method != method {
		t.Fatalf("decode %s request: %+v, %v", method, m, err)
	}
	assertBody(t, m.Params, params)
}

func roundTripResult[T any](t *testing.T, method Method, result T) {
	t.Helper()
	frame, err := EncodeResultFor(7, method, result)
	if err != nil {
		t.Fatalf("encode %s result: %v", method, err)
	}
	m, err := NewReader(bytes.NewReader(frame)).Read(method)
	if err != nil || m.ID != 7 || m.Method != "" || m.Error != nil {
		t.Fatalf("decode %s result: %+v, %v", method, m, err)
	}
	assertBody(t, m.Result, result)
}

func roundTripNotification[T any](t *testing.T, method Method, params T) {
	t.Helper()
	frame, err := EncodeNotification(method, params)
	if err != nil {
		t.Fatalf("encode %s notification: %v", method, err)
	}
	m, err := NewReader(bytes.NewReader(frame)).Read(MethodExecuteRun)
	if err != nil || m.ID != 0 || m.Method != method {
		t.Fatalf("decode %s notification: %+v, %v", method, m, err)
	}
	assertBody(t, m.Params, params)
}

func assertBody[T any](t *testing.T, data []byte, want T) {
	t.Helper()
	var got T
	if err := DecodeObject(data, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("decode %s: got %v with error %v, want %v", data, got, err, want)
	}
}

func TestRPCErrorRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		id     int64
		method Method
		code   RPCErrorCode
	}{
		{0, "", RPCParseError}, {0, "", RPCInvalidRequest},
		{7, MethodHandshake, RPCInvalidParams}, {7, Method("example/unknown"), RPCMethodNotFound},
		{7, MethodExecuteRun, RPCInternalError},
	} {
		want := RPCError{Code: tc.code, Message: "RPC failure"}
		frame, err := EncodeError(tc.id, tc.method, want)
		if err != nil {
			t.Fatal(err)
		}
		m, err := NewReader(bytes.NewReader(frame)).Read(tc.method)
		if err != nil || m.ID != tc.id || m.Error == nil || *m.Error != want || len(m.Result) != 0 {
			t.Fatalf("decode %s: %+v, %v", frame, m, err)
		}
	}
}

func TestRejectInvalidFrames(t *testing.T) {
	for name, frame := range map[string]string{
		"empty":              "",
		"batch":              `[{"jsonrpc":"2.0","id":1,"result":{}}]`,
		"scalar":             `null`,
		"malformed":          `{"jsonrpc":"2.0","id":1,"result":`,
		"two messages":       `{"jsonrpc":"2.0","id":1,"result":{}} {}`,
		"wrong version":      `{"jsonrpc":"1.0","id":1,"result":{}}`,
		"missing version":    `{"id":1,"result":{}}`,
		"unknown field":      `{"jsonrpc":"2.0","id":1,"result":{},"private_field":"secret"}`,
		"incorrect case":     `{"JSONRPC":"2.0","id":1,"result":{}}`,
		"duplicate envelope": `{"jsonrpc":"2.0","id":1,"\u0069d":1,"result":{}}`,
		"duplicate nested":   `{"jsonrpc":"2.0","id":1,"method":"config/validate","params":{"config":{"a":[{"x":0,"x":1}]}}}`,
		"invalid UTF-8":      "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"value\":\"\xff\"}}",
		"unpaired surrogate": `{"jsonrpc":"2.0","id":1,"result":{"value":"\uD800"}}`,
		"embedded newline":   "{\"jsonrpc\":\"2.0\",\n\"id\":1,\"result\":{}}",
		"literal CR":         "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\r",
		"null ID":            `{"jsonrpc":"2.0","id":null,"result":{}}`,
		"string ID":          `{"jsonrpc":"2.0","id":"1","result":{}}`,
		"negative ID":        `{"jsonrpc":"2.0","id":-1,"result":{}}`,
		"zero ID":            `{"jsonrpc":"2.0","id":0,"result":{}}`,
		"exponent ID":        `{"jsonrpc":"2.0","id":1e0,"result":{}}`,
		"overflow ID":        `{"jsonrpc":"2.0","id":9223372036854775808,"result":{}}`,
		"missing ID":         `{"jsonrpc":"2.0","result":{}}`,
		"event with ID":      `{"jsonrpc":"2.0","id":1,"method":"execute/event","params":{}}`,
		"call with no ID":    `{"jsonrpc":"2.0","method":"execute/run","params":{}}`,
		"positional params":  `{"jsonrpc":"2.0","id":1,"method":"execute/run","params":[]}`,
		"missing params":     `{"jsonrpc":"2.0","id":1,"method":"execute/run"}`,
		"params in reply":    `{"jsonrpc":"2.0","id":1,"params":{},"result":{}}`,
		"null result":        `{"jsonrpc":"2.0","id":1,"result":null}`,
		"result and error":   `{"jsonrpc":"2.0","id":1,"result":{},"error":null}`,
		"null error":         `{"jsonrpc":"2.0","id":1,"error":null}`,
		"unknown RPC code":   `{"jsonrpc":"2.0","id":1,"error":{"code":5,"message":"secret"}}`,
		"unknown RPC field":  `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"secret","extra":1}}`,
		"RPC error lacks ID": `{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"secret"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeFrame([]byte(frame), "")
			if !errors.Is(err, ErrInvalidFrame) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("DecodeFrame error = %v", err)
			}
		})
	}
}

func TestStrictBodyDecoding(t *testing.T) {
	var params ExecuteRunParams
	for _, body := range []string{
		`{"policy":{"time_out_ms":100}}`, `{"Policy":{}}`, `{"launch_env":{"a":"b","a":"c"}}`,
		`{"policy":{"timeout_ms":1e3}}`, `{"policy":{"timeout_ms":1.5}}`, `{"policy":{"timeout_ms":"1"}}`,
		`{"policy":{"timeout_ms":9223372036854775808}}`, `{"config":{"x":1,"x":2}}`, `null`, `[]`,
	} {
		if err := DecodeObject([]byte(body), &params); !errors.Is(err, ErrInvalidBody) {
			t.Errorf("DecodeObject(%s) = %v", body, err)
		}
	}
	// Config, output schemas and agent JSON have application-defined members.
	if err := DecodeObject([]byte(`{"config":{"unknown":1e99999}}`), &params); err != nil {
		t.Fatal(err)
	}
	var result ExecuteRunResult
	if err := DecodeObject([]byte(`{"reported":{"host_exit_code":0}}`), &result); !errors.Is(err, ErrInvalidBody) {
		t.Fatalf("accepted a Host fact in the Plugin report: %v", err)
	}
}

func TestFrameBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, suffix string
		readMethod           Method
		limit                int
	}{
		{"control reply", `{"jsonrpc":"2.0","id":7,"result":{"text":"`, `"}}`, MethodHandshake, MaxControlFrameBytes},
		{"control request", `{"jsonrpc":"2.0","id":7,"method":"config/validate","params":{"config":{"text":"`, `"}}}`, "", MaxControlFrameBytes},
		{"fixtures reply", `{"jsonrpc":"2.0","id":7,"result":{"native_tool_prompt":"`, `"}}`, MethodVerifyFixtures, MaxControlFrameBytes},
		{"event during execute", `{"jsonrpc":"2.0","method":"execute/event","params":{"message":"`, `"}}`, MethodExecuteRun, MaxControlFrameBytes},
		{"execute reply", `{"jsonrpc":"2.0","id":7,"result":{"text":"`, `"}}`, MethodExecuteRun, MaxExecuteFrameBytes},
		{"execute request", `{"jsonrpc":"2.0","id":7,"method":"execute/run","params":{"prompt":"`, `"}}`, "", MaxExecuteFrameBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			padding := tc.limit - len(tc.prefix) - len(tc.suffix)
			frame := tc.prefix + strings.Repeat("x", padding) + tc.suffix + "\n"
			if _, err := NewReader(strings.NewReader(frame)).Read(tc.readMethod); err != nil {
				t.Fatalf("frame at limit: %v", err)
			}
			atEOF := NewReader(strings.NewReader(frame[:len(frame)-1]))
			_, err := atEOF.Read(tc.readMethod)
			if !errors.Is(err, ErrTruncatedFrame) {
				t.Fatalf("partial frame at limit: %v", err)
			}
			if _, err := NewReader(strings.NewReader(" " + frame)).Read(tc.readMethod); !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("frame over limit: %v", err)
			}
		})
	}
}

func TestEncodeFrameBounds(t *testing.T) {
	params := ExecuteEventParams{
		Timestamp: Timestamp{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, Kind: EventLog,
	}
	frame, err := EncodeNotification(MethodExecuteEvent, params)
	if err != nil {
		t.Fatal(err)
	}
	params.Message = strings.Repeat("x", MaxControlFrameBytes-(len(frame)-1))
	frame, err = EncodeNotification(MethodExecuteEvent, params)
	if err != nil || len(frame) != MaxControlFrameBytes+1 {
		t.Fatalf("encode exact limit = %d bytes, %v", len(frame), err)
	}
	params.Message += "x"
	if _, err := EncodeNotification(MethodExecuteEvent, params); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize event: %v", err)
	}
	if _, err := EncodeResultFor(1, MethodExecuteRun, map[string]string{"text": strings.Repeat("x", MaxExecuteFrameBytes)}); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize execute result: %v", err)
	}
}

func TestReaderSeparatesMessagesAndRequiresLF(t *testing.T) {
	const event = `{"jsonrpc":"2.0","method":"execute/event","params":{"message":"first\nsecond"}}`
	const result = `{"jsonrpc":"2.0","id":5,"result":{}}`
	reader := NewReader(strings.NewReader(event + "\n" + result + "\n"))
	if m, err := reader.Read(MethodExecuteRun); err != nil || m.Method != MethodExecuteEvent {
		t.Fatalf("first message = %+v, %v", m, err)
	}
	if m, err := reader.Read(MethodExecuteRun); err != nil || m.ID != 5 {
		t.Fatalf("second message = %+v, %v", m, err)
	}
	if _, err := reader.Read(MethodExecuteRun); err != io.EOF {
		t.Fatalf("read at EOF = %v", err)
	}
	for _, tc := range []struct {
		frame string
		err   error
	}{
		{result, ErrTruncatedFrame}, {result + "\r\n", ErrInvalidFrame}, {"\n", ErrInvalidFrame},
	} {
		if _, err := NewReader(strings.NewReader(tc.frame)).Read(MethodExecuteRun); !errors.Is(err, tc.err) {
			t.Fatalf("read %q = %v, want %v", tc.frame, err, tc.err)
		}
	}
}

func TestTimestampUsesUTC(t *testing.T) {
	stamp := Timestamp{time.Date(2026, 2, 3, 10, 15, 20, 987654321, time.FixedZone("fixture", 3600))}
	encoded, err := stamp.MarshalJSON()
	if err != nil || string(encoded) != `"2026-02-03T09:15:20.987654321Z"` {
		t.Fatalf("timestamp = %s, %v", encoded, err)
	}
	for _, input := range []string{
		`null`, `"2026-02-03T09:15:20+00:00"`, `"2026-02-03T09:15:20.1234567890Z"`,
		`"2026-02-03T09:15:20,1Z"`, `"2026-02-30T09:15:20Z"`,
	} {
		if err := stamp.UnmarshalJSON([]byte(input)); err == nil {
			t.Errorf("accepted invalid UTC timestamp %s", input)
		}
	}
}

func TestExecuteResultOutcomeValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result ExecuteRunResult
		valid  bool
	}{
		{"completed", ExecuteRunResult{OK: new(true), ErrorDetail: ErrorDetail{Outcome: OutcomeCompleted, FailureKind: FailureNone}, Reported: &ExecutionReport{}}, true},
		{"timeout", ExecuteRunResult{OK: new(false), ErrorDetail: ErrorDetail{Outcome: OutcomeTimedOut, FailureKind: FailureTimeout, Message: "deadline expired"}, Reported: &ExecutionReport{}}, true},
		{"missing ok", ExecuteRunResult{ErrorDetail: ErrorDetail{Outcome: OutcomeTimedOut, FailureKind: FailureTimeout, Message: "deadline expired"}, Reported: &ExecutionReport{}}, false},
		{"missing report", ExecuteRunResult{OK: new(true), ErrorDetail: ErrorDetail{Outcome: OutcomeCompleted, FailureKind: FailureNone}}, false},
		{"success with error", ExecuteRunResult{OK: new(true), ErrorDetail: ErrorDetail{Outcome: OutcomeFailed, FailureKind: FailureEnvError}, Reported: &ExecutionReport{}}, false},
		{"failure with mismatched kind", ExecuteRunResult{OK: new(false), ErrorDetail: ErrorDetail{Outcome: OutcomeIdleTimedOut, FailureKind: FailureTimeout, Message: "deadline expired"}, Reported: &ExecutionReport{}}, false},
		{"failure without diagnostic", ExecuteRunResult{OK: new(false), ErrorDetail: ErrorDetail{Outcome: OutcomeFailed, FailureKind: FailureEnvError}, Reported: &ExecutionReport{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.result.ValidateOutcome(); (err == nil) != tc.valid {
				t.Fatalf("ValidateOutcome = %v, valid = %t", err, tc.valid)
			}
		})
	}
}
