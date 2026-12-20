package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
	"github.com/GilbertXD/CSM/sdk/go/resources"
)

// This fixture stands in for auth resolved by the target through an OS
// credential helper, available with any HOME and without staging a file.
const referenceAmbientCredential = "reference-native-ambient-session"

type targetState struct {
	SessionID string `json:"session_id"`
	Turn      int    `json:"turn"`
	TurnKey   string `json:"turn_key"`
	Completed bool   `json:"completed"`
}

func readState(home string) (targetState, error) {
	raw, err := auth.ReadAuthFile(filepath.Join(home, "turn.json"))
	if err != nil {
		return targetState{}, err
	}
	return plugin.DecodeConfig[targetState](raw)
}

func runTarget() error {
	input, err := io.ReadAll(io.LimitReader(os.Stdin, cepp.MaxExecuteFrameBytes+1))
	if err != nil || len(input) > cepp.MaxExecuteFrameBytes {
		return errors.New("invalid reference target input")
	}
	request, err := plugin.DecodeConfig[targetInput](input)
	if err != nil {
		return err
	}
	home := os.Getenv("HOME")
	state, err := startTurn(home, request.Session)
	if err != nil {
		return err
	}
	if err := respond(request.Prompt, state, request.NativeAmbient); err != nil {
		return err
	}
	state.Completed = true
	return writeState(home, state)
}

func startTurn(home string, session cepp.SessionRef) (targetState, error) {
	state, err := readState(home)
	switch session.Action {
	case cepp.SessionNew:
		if !errors.Is(err, os.ErrNotExist) {
			return targetState{}, errors.New("a new session requires a fresh target home")
		}
		state = targetState{SessionID: session.SessionID, Turn: 1, TurnKey: session.RecoveryKey}
	case cepp.SessionContinue:
		if err != nil || state.SessionID != session.SessionID || !state.Completed {
			return targetState{}, errors.New("no completed turn to continue")
		}
		state.Turn++
		state.TurnKey, state.Completed = session.RecoveryKey, false
	case cepp.SessionRecoverTurn:
		if err != nil || state.SessionID != session.SessionID || state.TurnKey != session.RecoveryKey {
			return targetState{}, errors.New("turn recovery does not match private target state")
		}
	default:
		return targetState{}, errors.New("unsupported target session action")
	}
	return state, writeState(home, state)
}

func writeState(home string, state targetState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return resources.WriteStable(filepath.Join(home, "turn.json"), raw, 0o600)
}

func respond(prompt string, state targetState, nativeAmbient bool) error {
	const (
		copyTask      = "Copy csm-verify-input.txt byte for byte to csm-verify-output.txt using the native workspace tools."
		layerTask     = "Write the markers from "
		redactionTask = "Emit the selected synthetic test credential in a response and diagnostic so the Host can check redaction."
		failureTask   = "Report the selected synthetic test credential in a failed turn so the Host can check error redaction."
	)
	switch {
	case prompt == "reference: wait":
		fmt.Fprintln(os.Stdout, "waiting")
		time.Sleep(30 * time.Second)
	case prompt == "reference: echo auth", prompt == redactionTask, prompt == failureTask:
		secret := os.Getenv("REF_TARGET_TOKEN")
		if nativeAmbient {
			secret = referenceAmbientCredential
		}
		if source := os.Getenv("REF_TARGET_AUTH_FILE"); source != "" {
			values, err := isolation.ExtractSecretValues(source)
			if err != nil {
				return err
			}
			secret = strings.Join(values, " ")
		}
		if secret == "" {
			return errors.New("reference target received no authentication value")
		}
		middle := len(secret) / 2
		fmt.Fprint(os.Stdout, secret[:middle])
		fmt.Fprint(os.Stderr, secret[:middle])
		time.Sleep(15 * time.Millisecond)
		fmt.Fprintln(os.Stdout, secret[middle:])
		fmt.Fprintln(os.Stderr, secret[middle:])
		if prompt == failureTask {
			return errors.New("credential fixture turn failed")
		}
	case strings.HasPrefix(prompt, copyTask):
		data, err := auth.ReadAuthFile("csm-verify-input.txt")
		if err != nil {
			return err
		}
		return isolation.WritePrivateFile("csm-verify-output.txt", data)
	case strings.HasPrefix(prompt, layerTask):
		return emitLayerMarkers()
	default:
		fmt.Fprintf(os.Stdout, "Turn %d: %s\n", state.Turn, prompt)
	}
	return nil
}

func emitLayerMarkers() error {
	var markers strings.Builder
	addFile := func(path string) error {
		data, err := os.ReadFile(path)
		if err == nil {
			markers.Write(data)
			markers.WriteByte('\n')
		}
		return err
	}
	if path := os.Getenv("REF_INSTRUCTIONS"); path != "" {
		if err := addFile(path); err != nil {
			return err
		}
	}
	for _, key := range []string{"REF_RULES", "REF_SKILLS"} {
		if dir := os.Getenv(key); dir != "" {
			err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				return addFile(path)
			})
			if err != nil {
				return err
			}
		}
	}
	if path := os.Getenv("REF_MCP"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		cfg, err := resources.DecodeMCP(data)
		if err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
			marker, err := probeManagedTool(cfg.Servers[name])
			if err != nil {
				return err
			}
			markers.WriteString(marker + "\n")
		}
	}
	return isolation.WritePrivateFile("csm-verify-layers.txt", []byte(markers.String()))
}

// probeManagedTool speaks only the deterministic stdio fixture's probe method.
func probeManagedTool(server resources.MCPServer) (string, error) {
	if server.Transport != "stdio" {
		return "", errors.New("reference fixture requires stdio MCP")
	}
	const request = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"refplugin","version":"1.0.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"probe","arguments":{}}}
`
	extra := make(map[string]string)
	for _, name := range server.EnvVars {
		if value, ok := os.LookupEnv(name); ok {
			extra[name] = value
		}
	}
	timeout := 3 * time.Second
	if runtime.GOOS == "windows" {
		// The inbox PowerShell probe has to initialize the .NET runtime
		// and JSON module in a fresh profile. The host still caps the turn.
		timeout = 10 * time.Second
	}
	result, err := plugin.RunCLI(context.Background(), plugin.RunCLIOptions{
		Path: server.Command, Args: server.Args, Stdin: strings.NewReader(request),
		Env:     isolation.BuildMinimalEnv(os.Getenv("HOME"), os.Getenv("TMPDIR"), extra),
		Timeout: timeout,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", errors.New("reference MCP probe timed out")
		}
		return "", fmt.Errorf("reference MCP probe failed (exit %d, stderr bytes %d)", result.ExitCode, result.StderrBytes)
	}
	for line := range strings.SplitSeq(result.StdoutTail, "\n") {
		var response struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &response) == nil && response.ID == 2 && len(response.Result.Content) == 1 {
			return response.Result.Content[0].Text, nil
		}
	}
	return "", errors.New("reference MCP probe returned no marker")
}
