// Package plugintest provides developer-side self-checks for CEPP plugins.
// The helpers have no admission authority and never write VerificationRecords.
package plugintest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
	"github.com/GilbertXD/CSM/sdk/go/process"
)

type connection struct {
	in   io.WriteCloser
	out  io.ReadCloser
	wait func() error
}

// Harness sends CEPP requests to a handler or to a fresh process per request.
// Each harness supports one active execution at a time.
type Harness struct {
	start  func(context.Context) (connection, error)
	mu     sync.Mutex
	active *execution
}

type execution struct {
	in       io.Writer
	stepID   string
	canceled bool
}

// NewInProcess uses io.Pipe to exercise actual CEPP framing around a handler.
func NewInProcess(handler plugin.Handler) *Harness {
	return &Harness{start: func(ctx context.Context) (connection, error) {
		serverIn, clientOut := io.Pipe()
		clientIn, serverOut := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := plugin.ServeIO(ctx, serverIn, serverOut, handler)
			_ = serverIn.Close()
			_ = serverOut.Close()
			done <- err
		}()
		return connection{in: clientOut, out: clientIn, wait: func() error { return <-done }}, nil
	}}
}

// NewSubprocess starts the compiled plugin binary over stdio.
func NewSubprocess(binaryPath string) *Harness {
	return &Harness{start: func(ctx context.Context) (connection, error) {
		cmd := exec.CommandContext(ctx, binaryPath)
		cmd.Cancel = nil
		in, err := cmd.StdinPipe()
		if err != nil {
			return connection{}, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			in.Close()
			return connection{}, err
		}
		group, err := process.Start(cmd, nil, true)
		if err != nil {
			in.Close()
			out.Close()
			return connection{}, err
		}
		finished := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(finished)
			_ = group.Kill()
		})
		return connection{in: in, out: out, wait: func() error {
			err := cmd.Wait()
			if !stop() {
				<-finished
			}
			return errors.Join(err, group.Close())
		}}, nil
	}}
}

// Call sends a control request. It also lets tests exercise custom methods
// and malformed method parameters.
func (h *Harness) Call(ctx context.Context, method cepp.Method, params, result any) error {
	if method == cepp.MethodExecuteRun {
		return errors.New("use Harness.Execute for execute/run")
	}
	return h.exchange(ctx, method, params, result, nil, nil)
}

func call[R any](ctx context.Context, h *Harness, method cepp.Method, params any) (R, error) {
	var result R
	err := h.Call(ctx, method, params, &result)
	return result, err
}

func (h *Harness) Handshake(ctx context.Context) (cepp.PluginMetadata, error) {
	return call[cepp.PluginMetadata](ctx, h, cepp.MethodHandshake, cepp.HandshakeParams{ProtocolVersion: cepp.ProtocolVersion})
}
func (h *Harness) ValidateConfig(ctx context.Context, p cepp.ConfigParams) (cepp.ValidateConfigResult, error) {
	return call[cepp.ValidateConfigResult](ctx, h, cepp.MethodValidateConfig, p)
}
func (h *Harness) InspectLocal(ctx context.Context, p cepp.InspectLocalParams) (cepp.InspectLocalResult, error) {
	return call[cepp.InspectLocalResult](ctx, h, cepp.MethodInspectLocal, p)
}
func (h *Harness) ProbeVersion(ctx context.Context, p cepp.ConfigParams) (cepp.ProbeVersionResult, error) {
	return call[cepp.ProbeVersionResult](ctx, h, cepp.MethodProbeVersion, p)
}
func (h *Harness) DescribePolicy(ctx context.Context, p cepp.DescribePolicyParams) (cepp.DescribePolicyResult, error) {
	d, err := call[cepp.DescribePolicyResult](ctx, h, cepp.MethodDescribePolicy, p)
	if err == nil {
		err = d.Validate()
	}
	return d, err
}
func (h *Harness) CheckReadiness(ctx context.Context, p cepp.CheckReadinessParams) (cepp.CheckReadinessResult, error) {
	return call[cepp.CheckReadinessResult](ctx, h, cepp.MethodCheckReadiness, p)
}
func (h *Harness) PrepareRun(ctx context.Context, p cepp.PrepareRunParams) (cepp.PrepareRunResult, error) {
	return call[cepp.PrepareRunResult](ctx, h, cepp.MethodPrepareRun, p)
}
func (h *Harness) Preflight(ctx context.Context, p cepp.PreflightParams) (cepp.PreflightResult, error) {
	return call[cepp.PreflightResult](ctx, h, cepp.MethodPreflight, p)
}
func (h *Harness) VerifyFixtures(ctx context.Context, p cepp.VerifyFixturesParams) (cepp.VerifyFixturesResult, error) {
	return call[cepp.VerifyFixturesResult](ctx, h, cepp.MethodVerifyFixtures, p)
}

func (h *Harness) Execute(ctx context.Context, p cepp.ExecuteRunParams, event func(cepp.ExecuteEventParams)) (cepp.ExecuteRunResult, error) {
	var result cepp.ExecuteRunResult
	err := h.exchange(ctx, cepp.MethodExecuteRun, p, &result, &execution{stepID: p.StepID}, event)
	if err == nil {
		err = result.ValidateOutcome()
	}
	return result, err
}

// Cancel sends a cancellation for the active execution. An event callback may
// call it directly. Further cancellations for the same execution are ignored.
func (h *Harness) Cancel(reason cepp.CancelReason) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	active := h.active
	if active == nil || active.in == nil {
		return errors.New("no active execution")
	}
	if active.canceled {
		return nil
	}
	frame, err := cepp.EncodeNotification(cepp.MethodExecuteCancel, cepp.ExecuteCancelParams{StepID: active.stepID, Reason: reason})
	if err == nil {
		_, err = active.in.Write(frame)
	}
	if err == nil {
		active.canceled = true
	}
	return err
}

// RPCError reports an error returned in a JSON-RPC response.
type RPCError struct{ cepp.RPCError }

func (e *RPCError) Error() string { return fmt.Sprintf("CEPP RPC %d: %s", e.Code, e.Message) }

func (h *Harness) exchange(ctx context.Context, method cepp.Method, params, result any, active *execution, event func(cepp.ExecuteEventParams)) (err error) {
	frame, err := cepp.EncodeRequest(1, method, params)
	if err != nil {
		return err
	}
	if active != nil {
		h.mu.Lock()
		if h.active != nil {
			h.mu.Unlock()
			return errors.New("another execution is active")
		}
		h.active = active
		h.mu.Unlock()
		defer func() {
			h.mu.Lock()
			h.active = nil
			h.mu.Unlock()
		}()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := h.start(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		conn.in.Close()
		conn.out.Close()
	})
	defer func() {
		conn.in.Close()
		conn.out.Close()
		if err != nil {
			cancel()
		}
		waitErr := conn.wait()
		stop()
		if ctx.Err() != nil && err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = waitErr
		}
	}()
	if _, err := conn.in.Write(frame); err != nil {
		return err
	}
	if active != nil {
		h.mu.Lock()
		active.in = conn.in
		h.mu.Unlock()
	} else {
		_ = conn.in.Close()
	}
	reader := cepp.NewReader(conn.out)
	for {
		msg, err := reader.Read(method)
		if err != nil {
			return err
		}
		if method == cepp.MethodExecuteRun && msg.Method == cepp.MethodExecuteEvent {
			var params cepp.ExecuteEventParams
			if err := cepp.DecodeObject(msg.Params, &params); err != nil || !params.Kind.Valid() {
				return cepp.ErrInvalidBody
			}
			if event != nil {
				event(params)
			}
			continue
		}
		if msg.ID != 1 || msg.Method != "" {
			return cepp.ErrInvalidFrame
		}
		_ = conn.in.Close()
		if _, err := reader.Read(method); err != io.EOF {
			return errors.New("unexpected data after the CEPP response")
		}
		if msg.Error != nil {
			return &RPCError{*msg.Error}
		}
		if method == cepp.MethodHandshake {
			if _, err := cepp.ValidateMetadataMembers(msg.Result); err != nil {
				return err
			}
		}
		return cepp.DecodeObject(msg.Result, result)
	}
}
