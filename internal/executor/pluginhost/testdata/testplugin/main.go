// The fixture is built independently of the Host and imports only the standard library.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type object = map[string]any

const name = "test-plugin"

func metadata() object {
	return object{
		"protocol_version": "cepp/v1", "name": name, "plugin_version": "1.0.0",
		"simulated": true, "summary": "Standalone CEPP test executor",
		"capabilities": object{
			"native_sandbox": false, "network_isolation": false, "output_schema": true,
			"session_resume": true, "interrupted_turn_recovery": true, "streaming_events": true,
			"paused_limit": true, "managed_skills": false, "managed_mcp": false,
		},
		"security_defaults": security(""),
		"version_support":   object{"verified_versions": []string{"1.0.0"}, "incompatible_versions": []string{"0.9.0"}},
		"config_schema":     object{"scenario": "string", "target_binary": "string"},
		"default_config":    object{"scenario": "happy_path"}, "unsupported_policies": []string{},
	}
}

func security(workspace string) object {
	out := object{"native_sandbox_enforced": false, "sandbox_mode": "none", "network_isolated": false, "approval_mode": ""}
	if workspace != "" {
		out["workspace_path"] = workspace
	}
	return out
}

type request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type config struct {
	Scenario     string `json:"scenario"`
	TargetBinary string `json:"target_binary,omitempty"`
}

type params struct {
	Config config `json:"config"`
	Auth   struct {
		EnvVar string `json:"env_var"`
	} `json:"auth"`
	Dirs struct {
		Config  string `json:"instance_config_dir"`
		Session string `json:"session_data_dir"`
		Step    string `json:"step_artifact_dir"`
	} `json:"dirs"`
	Session struct {
		ID     string `json:"session_id"`
		Action string `json:"action"`
		Key    string `json:"recovery_key"`
	} `json:"session"`
	Workspace string            `json:"workspace"`
	Prompt    string            `json:"prompt"`
	Schema    json.RawMessage   `json:"output_schema"`
	LaunchEnv map[string]string `json:"launch_env"`
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--metadata":
			write(metadata())
		case "--helper":
			helper(os.Args[2])
		default:
			os.Exit(2)
		}
		return
	}
	binary, err := os.Executable()
	must(err)
	must(os.WriteFile(filepath.Join(filepath.Dir(binary), ".fixture-launched"), []byte("launched\n"), 0o600))
	if os.Getenv("CSM_EXEC_LOCK_FD") == "3" {
		mode, _ := os.ReadFile(filepath.Join(filepath.Dir(binary), ".fault"))
		switch strings.TrimSpace(string(mode)) {
		case "blocked_stdin":
			stayAlive()
		case "startup_crash":
			os.Exit(42)
		}
	}
	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 32<<10), (8<<20)+1)
	if !reader.Scan() {
		return
	}
	var req request
	must(json.Unmarshal(reader.Bytes(), &req))
	var p params
	must(json.Unmarshal(req.Params, &p))
	switch req.Method {
	case "plugin/handshake":
		respond(req.ID, metadata())
	case "config/validate":
		var input struct {
			Config json.RawMessage `json:"config"`
		}
		must(json.Unmarshal(req.Params, &input))
		var c config
		if len(input.Config) == 0 || input.Config[0] != '{' || jsonv2.Unmarshal(input.Config, &c, jsonv2.RejectUnknownMembers(true)) != nil {
			respond(req.ID, object{"config": nil, "error": detail("failed", "env_error", "invalid plugin configuration", false)})
			return
		}
		if c.Scenario == "" {
			c.Scenario = "happy_path"
		}
		respond(req.ID, object{"config": c, "error": nil})
	case "local/inspect":
		secret := os.Getenv(p.Auth.EnvVar)
		respond(req.ID, object{
			"binary": object{"available": true, "resolved_path": "/bin/sh", "source": "fixture"},
			"auth_prerequisites": object{"env_api_key_set": secret != "", "auth_file_present": false,
				"local_prerequisites_met": true, "note": "local " + secret},
			"effective_config": p.Config, "error": nil,
		})
	case "version/probe":
		respond(req.ID, version(p.Config))
	case "readiness/check":
		if p.Config.Scenario == "slow_control" {
			time.Sleep(3200 * time.Millisecond)
		}
		respond(req.ID, object{"ok": true, "live_auth_verified": p.Config.Scenario == "claims_live_auth", "cli_version": version(p.Config),
			"checks": []object{{"name": "config", "ok": true, "skipped": false, "message": "valid"}}})
	case "run/prepare":
		var input object
		must(json.Unmarshal(req.Params, &input))
		out := object{"config": p.Config, "auth": input["auth"], "default_idle_timeout_ms": 0, "error": nil}
		if name, ok := input["instance_name"]; ok {
			out["instance_name"] = name
		}
		respond(req.ID, out)
	case "execute/preflight":
		if p.Config.Scenario == "slow_control" {
			time.Sleep(3200 * time.Millisecond)
		}
		var failure object
		if p.Config.Scenario == "missing_binary" {
			failure = detail("failed", "binary_not_found", "fixture target is missing", false)
		}
		respond(req.ID, object{"error": failure})
	case "execute/run":
		execute(reader, req.ID, p)
	default:
		write(object{"jsonrpc": "2.0", "id": req.ID, "error": object{"code": -32601, "message": "unknown method"}})
	}
}

func version(cfg config) object {
	scenario := cfg.Scenario
	if scenario == "oversized_control" {
		return object{"probe_ok": false, "probe_error": strings.Repeat("x", 256<<10)}
	}
	if scenario == "failed_probe" || scenario == "missing_binary" {
		return object{"probe_ok": false, "probe_error": "fixture version probe failed"}
	}
	normalized := "1.0.0"
	switch scenario {
	case "unknown_version":
		normalized = "2.0.0"
	case "incompatible_version":
		normalized = "0.9.0"
	}
	target := cfg.TargetBinary
	if target == "" {
		target = "/bin/sh"
	}
	path, err := filepath.EvalSymlinks(target)
	must(err)
	binary, err := os.ReadFile(path)
	must(err)
	digest := fmt.Sprintf("%x", sha256.Sum256(binary))
	if scenario == "wrong_target_digest" {
		digest = strings.Repeat("0", 64)
	}
	return object{"probe_ok": true, "binary_path": path, "binary_sha256": digest,
		"raw": "fixture " + normalized, "normalized": normalized}
}

func execute(reader *bufio.Scanner, id int64, p params) {
	if os.Getenv("CSM_EXEC_LOCK_FD") != "3" {
		os.Exit(19)
	}
	lock := os.NewFile(3, "exec.lock")
	if _, err := lock.Stat(); err != nil {
		os.Exit(20)
	}
	defer lock.Close()

	reply := makeResult(p)
	secret := p.LaunchEnv["CSM_CONTRACT_TEST_TOKEN"]
	if secret == "" {
		secret = p.LaunchEnv["ORDINARY"]
	}
	switch scenario := p.Config.Scenario; scenario {
	case "cancel_with_grandchild", "orphan_grandchild_crash", "orphan_host_crash":
		cmd := exec.Command(os.Args[0], "--helper", filepath.Join(p.Dirs.Step, "helper.pid"))
		cmd.ExtraFiles = []*os.File{lock}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: scenario != "cancel_with_grandchild"}
		hostPID := os.Getppid()
		must(cmd.Start())
		if scenario == "orphan_grandchild_crash" {
			os.Exit(23)
		}
		if scenario == "orphan_host_crash" {
			for os.Getppid() == hostPID {
				time.Sleep(10 * time.Millisecond)
			}
			os.Exit(23)
		}
		stayAlive()
	case "idle_timeout":
		for {
			event("log", true, "still waiting")
			time.Sleep(25 * time.Millisecond)
		}
	case "late_success", "late_idle_success":
		if scenario == "late_idle_success" {
			event("log", false, "waiting for idle cancellation")
		} else {
			event("progress", true, "waiting for cancellation")
		}
		if reader.Scan() {
			var notification struct {
				Method string `json:"method"`
				Params struct {
					Reason string `json:"reason"`
				} `json:"params"`
			}
			must(json.Unmarshal(reader.Bytes(), &notification))
			if notification.Method == "execute/cancel" {
				must(os.WriteFile(filepath.Join(p.Dirs.Step, "cancel.reason"), []byte(notification.Params.Reason), 0o600))
			}
		}
	case "event_flood":
		for i := 0; i < 6000; i++ {
			event("progress", true, "fixture progress")
		}
	case "worktree_edit":
		const file = "fixture-result.txt"
		must(os.WriteFile(filepath.Join(p.Workspace, file), []byte("CEPP fixture changed this worktree\n"), 0o600))
		if structured, ok := reply["output"].(object)["structured"].(object); ok {
			structured["files_changed"] = []string{file}
		}
	case "protocol_error":
		writeFailure(id, reply, "invalid_result", "protocol_error", "agent JSON was malformed", false)
		return
	case "schema_mismatch":
		reply["output"] = object{"structured": object{"wrong": 1}}
	case "credential_redaction":
		event("progress", true, secret)
		fmt.Fprintln(os.Stderr, secret)
		reply["output"] = object{"text": secret}
		if len(p.Schema) != 0 {
			reply["output"] = object{"structured": object{"verdict": "accept", "notes": secret}}
		}
		reply["reported"].(object)["stderr_tail"] = secret
	case "credential_key":
		reply["output"] = object{"structured": object{secret: secret}}
	case "env_error":
		writeFailure(id, reply, "failed", "env_error", "fixture environment error "+secret, true)
		return
	case "missing_binary":
		writeFailure(id, reply, "failed", "binary_not_found", "fixture target is missing", false)
		return
	case "paused_limit":
		writeFailure(id, reply, "paused_limit", "paused_limit", "fixture usage limit", true)
		return
	case "interrupted_turn":
		if p.Session.Action != "recover_turn" {
			report := reply["reported"].(object)
			report["session"] = object{"executor": name, "action": "new", "session_id": "fixture-session", "recovery_key": "fixture-key"}
			writeFailure(id, reply, "paused_limit", "paused_limit", "fixture interrupted turn", true)
			return
		}
		if p.Session.Key != "fixture-key" {
			writeFailure(id, reply, "failed", "execution_error", "wrong turn recovery key", false)
			return
		}
	case "mid_crash":
		event("progress", true, "before crash")
		os.Exit(24)
	case "duplicate_response":
		respond(id, reply)
	case "wrong_id":
		id++
	case "unsolicited_response":
		respond(99, reply)
	case "oversized_execute":
		reply["output"] = object{"text": strings.Repeat("x", 8<<20)}
	case "oversized_event":
		event("progress", true, strings.Repeat("x", 256<<10))
	case "truncated":
		fmt.Print("{\"jsonrpc\":\"2.0\",\"id\":1")
		return
	case "malformed":
		fmt.Println("{bad}")
		return
	case "duplicate_key":
		fmt.Println(`{"jsonrpc":"2.0","id":1,"id":1,"result":{}}`)
		return
	case "unknown_field":
		reply["host_exit_code"] = 0
	case "missing_report_members":
		reply["reported"] = object{}
	case "false_security":
		reply["reported"].(object)["security_boundary"] = object{"native_sandbox_enforced": true, "sandbox_mode": "none"}
	case "bad_usage":
		reply["reported"].(object)["usage"] = object{"known": true, "input_tokens": 1, "cached_input_tokens": 2}
	case "batch":
		write([]object{{"jsonrpc": "2.0", "id": id, "result": reply}})
		return
	case "artifact_escape":
		reply["reported"].(object)["artifacts"] = object{"output_file": "../outside"}
	case "artifact_symlink":
		must(os.Symlink("target.log", filepath.Join(p.Dirs.Step, "alias")))
		reply["reported"].(object)["artifacts"] = object{"output_file": "alias"}
	}
	respond(id, reply)
}

func makeResult(p params) object {
	sessionID := p.Session.ID
	if sessionID == "" {
		sessionID = "fixture-session"
	}
	var note string
	if p.Dirs.Config != "" {
		must(os.WriteFile(filepath.Join(p.Dirs.Config, "fixture-config"), []byte("config"), 0o600))
	}
	if p.Dirs.Session != "" {
		path := filepath.Join(p.Dirs.Session, "state")
		if p.Session.Action == "new" {
			must(os.WriteFile(path, []byte(p.Prompt), 0o600))
		} else if previous, err := os.ReadFile(path); err == nil {
			note = fmt.Sprintf("%x", sha256.Sum256(previous))
		}
	}
	must(os.WriteFile(filepath.Join(p.Dirs.Step, "target.log"), []byte("fixture\n"), 0o600))
	output := object{"text": strings.TrimSpace("fixture build " + note)}
	if len(p.Schema) > 0 {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		must(json.Unmarshal(p.Schema, &schema))
		if _, builder := schema.Properties["status"]; builder {
			output = object{"structured": object{"status": "completed", "summary": "fixture build",
				"files_changed": []string{}, "commands_run": []string{}, "risks_or_notes": []string{}, "error_type": nil, "error_detail": nil}}
		} else {
			output = object{"structured": object{"verdict": "accept", "notes": note}}
		}
	}
	return object{
		"ok": true, "outcome": "completed", "failure_kind": "none", "message": "", "retryable": false,
		"output": output,
		"reported": object{
			"target_exit_code": 0, "duration_ms": 123456, "stdout_bytes": 8, "stderr_bytes": 0, "stderr_truncated": false,
			"artifacts": object{"stdout_log": "target.log"}, "security_boundary": security(p.Workspace),
			"session": object{"executor": name, "session_id": sessionID, "action": p.Session.Action},
			"usage": object{"known": true, "input_tokens": 2, "cached_input_tokens": 1,
				"output_tokens": 3, "total_tokens": 5, "reasoning_output_tokens": 1},
		},
	}
}

func writeFailure(id int64, reply object, outcome, kind, message string, retryable bool) {
	for key, value := range detail(outcome, kind, message, retryable) {
		reply[key] = value
	}
	reply["ok"], reply["output"] = false, nil
	respond(id, reply)
}

func detail(outcome, kind, message string, retryable bool) object {
	return object{"outcome": outcome, "failure_kind": kind, "message": message, "retryable": retryable}
}

func helper(marker string) {
	must(os.WriteFile(marker, []byte(fmt.Sprint(os.Getpid())), 0o600))
	stayAlive()
}

func stayAlive() {
	for {
		time.Sleep(time.Minute)
	}
}

func event(kind string, effective bool, message string) {
	write(object{"jsonrpc": "2.0", "method": "execute/event", "params": object{
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "kind": kind, "effective_progress": effective, "message": message,
	}})
}

func respond(id int64, result object) {
	write(object{"jsonrpc": "2.0", "id": id, "result": result})
}

func write(value any) {
	must(json.NewEncoder(os.Stdout).Encode(value))
}

func must(err error) {
	if err != nil && !errors.Is(err, os.ErrClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}
