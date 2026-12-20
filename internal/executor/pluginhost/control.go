package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/process"
)

const controlTimeout = 3 * time.Second

func (s *Store) handshake(ctx context.Context, record PluginRecord) error {
	var actual cepp.PluginMetadata
	err := callControl(ctx, record, "", "", cepp.MethodHandshake, cepp.HandshakeParams{ProtocolVersion: cepp.ProtocolVersion}, &actual,
		func(_ context.Context, cmd *exec.Cmd) error { return cmd.Start() })
	if err != nil {
		return fmt.Errorf("plugin handshake: %w", err)
	}
	if !matchesMetadata(record.Manifest.PluginMetadata, actual) {
		return errors.New("plugin handshake metadata disagrees with plugin.json")
	}
	return nil
}

func matchesMetadata(want, actual cepp.PluginMetadata) bool {
	// Compare config objects independently so JSON formatting and member order
	// are immaterial and numeric tokens remain exact.
	decode := func(raw json.RawMessage) (map[string]any, error) {
		var object map[string]any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		err := decoder.Decode(&object)
		return object, err
	}
	wantConfig, wantErr := decode(want.DefaultConfig)
	actualConfig, actualErr := decode(actual.DefaultConfig)
	if wantErr != nil || actualErr != nil || actualConfig == nil || !reflect.DeepEqual(wantConfig, actualConfig) {
		return false
	}
	want.DefaultConfig, actual.DefaultConfig = nil, nil
	return reflect.DeepEqual(want, actual)
}

func minimalEnv(homeOverride string) []string {
	env := []string{}
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ"} {
		if name == "HOME" && homeOverride != "" {
			env = append(env, "HOME="+homeOverride)
			continue
		}
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	if runtime.GOOS == "windows" {
		if homeOverride == "" {
			homeOverride, _ = os.UserHomeDir()
		}
		env = append(env, "USERPROFILE="+homeOverride, "TEMP="+os.TempDir(), "TMP="+os.TempDir(), "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	return env
}

// callControl handles a single request to an entry verified by the caller.
func callControl(ctx context.Context, record PluginRecord, homeOverride, authEnv string, method cepp.Method, params, result any, start func(context.Context, *exec.Cmd) error) error {
	request, err := cepp.EncodeRequest(1, method, params)
	if err != nil {
		return err
	}
	_, hasDeadline := ctx.Deadline()
	if !hasDeadline || (method != cepp.MethodCheckReadiness && method != cepp.MethodPreflight) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, controlTimeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer stdinRead.Close()
	defer stdinWrite.Close()
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer stdoutRead.Close()
	defer stdoutWrite.Close()

	path := record.EntryPath
	var scope *hostScope
	var tmp string
	if record.Manifest.EffectiveSandboxOwner() == cepp.SandboxHost {
		tmp, err = hostfs.MkdirTemp("", "csm-control-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		scope = &hostScope{writes: []string{tmp}}
	}
	protection := homeProtection{protected: record.Manifest.EnvironmentContract.ProtectedHostPaths, verificationHome: homeOverride}
	cmd, err := protection.command(path, scope)
	if err != nil {
		return err
	}
	cmd.Dir = filepath.Dir(path)
	cmd.Env = minimalEnv(homeOverride)
	if tmp != "" {
		cmd.Env = append(cmd.Env, "TMPDIR="+tmp)
	}
	if authEnv != "" {
		if value, ok := os.LookupEnv(authEnv); ok {
			cmd.Env = append(cmd.Env, authEnv+"="+value)
		}
	}
	cmd.Stdin, cmd.Stdout = stdinRead, stdoutWrite
	group, err := process.StartWith(cmd, nil, true, func() error { return start(ctx, cmd) })
	if err != nil {
		return fmt.Errorf("start plugin process: %w", err)
	}
	defer group.Close()
	stdinRead.Close()
	stdoutWrite.Close()

	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(finished)
		_ = group.Kill()
		stdinWrite.Close()
		stdoutRead.Close()
	})
	replyErr := exchangeControl(stdinWrite, stdoutRead, request, method, result)
	var rpc *controlRPCError
	if replyErr != nil && !errors.As(replyErr, &rpc) {
		_ = group.Kill()
	}
	waitErr := cmd.Wait()
	if !stop() {
		<-finished
	} else {
		// Clean up helpers that outlived the group leader and closed stdout.
		_ = group.Kill()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if waitErr != nil && (replyErr == nil || rpc != nil) {
		return fmt.Errorf("plugin process exited unsuccessfully: %w", waitErr)
	}
	return replyErr
}

// Only a well-formed reply followed by EOF and a clean exit is an RPC error.
// Never surface a peer's untrusted message as a Host diagnostic.
type controlRPCError struct{ code cepp.RPCErrorCode }

func (r *controlRPCError) Error() string { return fmt.Sprintf("plugin returned RPC error %d", r.code) }

func exchangeControl(stdin *os.File, stdout io.Reader, request []byte, method cepp.Method, result any) error {
	_, err := stdin.Write(request)
	stdin.Close()
	if err != nil {
		return errors.New("write plugin control request")
	}
	reader := cepp.NewReader(stdout)
	reply, err := reader.Read(method)
	if err != nil {
		return fmt.Errorf("read control response: %w", err)
	}
	if reply.ID != 1 || reply.Method != "" {
		return errors.New("unexpected plugin control response")
	}
	if reply.Error != nil {
		if _, err := reader.Read(method); err != io.EOF {
			return errors.New("unexpected data after plugin control response")
		}
		return &controlRPCError{code: reply.Error.Code}
	}
	if err := cepp.DecodeObject(reply.Result, result); err != nil {
		return err
	}
	if err := validateControlMembers(method, reply.Result); err != nil {
		return err
	}
	if _, err := reader.Read(method); err != io.EOF {
		return errors.New("unexpected data after plugin control response")
	}
	return nil
}

func validateControlMembers(method cepp.Method, raw json.RawMessage) error {
	if method == cepp.MethodHandshake {
		_, err := cepp.ValidateMetadataMembers(raw)
		return err
	}
	var fields map[string]json.RawMessage
	if err := cepp.DecodeObject(raw, &fields); err != nil {
		return err
	}
	var nonNull, nullable []string
	switch method {
	case cepp.MethodDescribePolicy:
		nonNull = []string{"model", "effort", "effort_by_model", "source"}
	case cepp.MethodValidateConfig:
		nullable = []string{"config", "error"}
	case cepp.MethodInspectLocal:
		nonNull, nullable = []string{"binary", "auth_prerequisites"}, []string{"effective_config", "error"}
	case cepp.MethodProbeVersion:
		nonNull = []string{"probe_ok"}
	case cepp.MethodCheckReadiness:
		nonNull = []string{"ok", "auth_prerequisites", "checks"}
	case cepp.MethodPrepareRun:
		nonNull, nullable = []string{"auth", "default_idle_timeout_ms"}, []string{"config", "error"}
	case cepp.MethodPreflight:
		nullable = []string{"error"}
	case cepp.MethodVerifyFixtures:
		nonNull = []string{"canary_files", "side_effect_probes", "native_tool_prompt"}
	}
	for _, key := range nullable {
		if fields[key] == nil {
			return cepp.ErrInvalidBody
		}
	}
	if err := cepp.RequireMembers(fields, nonNull); err != nil {
		return err
	}
	if method == cepp.MethodInspectLocal || method == cepp.MethodCheckReadiness {
		var auth map[string]json.RawMessage
		if err := cepp.DecodeObject(fields["auth_prerequisites"], &auth); err != nil {
			return err
		}
		return cepp.RequireMembers(auth, []string{"resolved_mode", "supported_modes", "isolation_compatible", "local_prerequisites_met",
			"env_api_key_set", "auth_file_present", "auth_home_ready", "login_required"})
	}
	return nil
}
