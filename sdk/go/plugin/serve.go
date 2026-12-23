// Package plugin provides a CEPP stdio server and composable plugin runtime tools.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Handler implements the CEPP v2 control and execution methods.
type Handler interface {
	Metadata() cepp.PluginMetadata
	ValidateConfig(context.Context, cepp.ConfigParams) (cepp.ValidateConfigResult, error)
	InspectLocal(context.Context, cepp.InspectLocalParams) (cepp.InspectLocalResult, error)
	ProbeVersion(context.Context, cepp.ConfigParams) (cepp.ProbeVersionResult, error)
	CheckReadiness(context.Context, cepp.CheckReadinessParams) (cepp.CheckReadinessResult, error)
	PrepareRun(context.Context, cepp.PrepareRunParams) (cepp.PrepareRunResult, error)
	Preflight(context.Context, cepp.PreflightParams) (cepp.PreflightResult, error)
	Execute(context.Context, cepp.ExecuteRunParams, *EventEmitter) (cepp.ExecuteRunResult, error)
}

// PolicyDescriber optionally reports local model and effort constraints.
// Implementing this hook must not initiate an upstream request.
type PolicyDescriber interface {
	DescribePolicy(context.Context, cepp.DescribePolicyParams) (cepp.DescribePolicyResult, error)
}

// CapabilitiesDescriber optionally reports extended local capability metadata
// such as supported MCP transports and usage accounting semantics.
type CapabilitiesDescriber interface {
	DescribeCapabilities(context.Context, cepp.DescribeCapabilitiesParams) (cepp.DescribeCapabilitiesResult, error)
}

// UsageDetailReader optionally supplies step-bound extended usage facts
// without modifying the strict cepp/v2 ExecuteRunResult frame.
type UsageDetailReader interface {
	ReadUsageDetail(context.Context, cepp.UsageDetailParams) (cepp.UsageDetailResult, error)
}

// FixtureProvider optionally supplies developer fixtures for Host verification.
type FixtureProvider interface {
	VerifyFixtures(context.Context, cepp.VerifyFixturesParams) (cepp.VerifyFixturesResult, error)
}

// DecodeConfig strictly decodes an object into the plugin's configuration type.
func DecodeConfig[T any](raw json.RawMessage) (T, error) {
	var out T
	if err := cepp.DecodeObject(raw, &out); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

// Serve handles a single request over the process's stdin and stdout.
func Serve(handler Handler) error {
	return ServeIO(context.Background(), os.Stdin, os.Stdout, handler)
}

// ServeIO handles a single request and any execution cancel notifications.
// The caller owns the streams and should close the input after ServeIO returns
// to release a cancellation watcher blocked in a read.
func ServeIO(ctx context.Context, r io.Reader, w io.Writer, handler Handler) error {
	reader := cepp.NewReader(r)
	msg, err := reader.Read("")
	if err != nil {
		if err == io.EOF {
			return nil
		}
		frame, _ := cepp.EncodeError(0, "", cepp.RPCError{Code: cepp.RPCInvalidRequest, Message: "Invalid CEPP request."})
		return writeFrame(w, frame)
	}
	if msg.ID <= 0 || msg.Method == "" {
		return cepp.ErrInvalidFrame
	}
	if msg.Method == cepp.MethodExecuteRun {
		return serveExecute(ctx, reader, w, msg, handler)
	}
	result, err := guarded(func() (any, error) {
		return dispatch(ctx, msg, handler)
	})
	frame, err := responseFrame(msg.ID, msg.Method, result, err)
	if err != nil {
		return err
	}
	return writeFrame(w, frame)
}

func dispatch(ctx context.Context, msg cepp.Message, h Handler) (any, error) {
	switch msg.Method {
	case cepp.MethodHandshake:
		return invoke(ctx, msg, func(_ context.Context, params cepp.HandshakeParams) (cepp.PluginMetadata, error) {
			if err := params.Validate(); err != nil {
				return cepp.PluginMetadata{}, err
			}
			return h.Metadata(), nil
		})
	case cepp.MethodValidateConfig:
		return invoke(ctx, msg, h.ValidateConfig)
	case cepp.MethodInspectLocal:
		return invoke(ctx, msg, h.InspectLocal)
	case cepp.MethodProbeVersion:
		return invoke(ctx, msg, h.ProbeVersion)
	case cepp.MethodCheckReadiness:
		return invoke(ctx, msg, h.CheckReadiness)
	case cepp.MethodPrepareRun:
		return invoke(ctx, msg, h.PrepareRun)
	case cepp.MethodPreflight:
		return invoke(ctx, msg, h.Preflight)
	case cepp.MethodDescribePolicy:
		if describer, ok := h.(PolicyDescriber); ok {
			p, err := DecodeConfig[cepp.DescribePolicyParams](msg.Params)
			if err != nil || p.Validate() != nil {
				return nil, cepp.ErrInvalidBody
			}
			description, err := describer.DescribePolicy(ctx, p)
			if err == nil && description.Validate() != nil {
				return nil, errors.New("invalid policy description")
			}
			return description, err
		}
	case cepp.MethodDescribeCapabilities:
		if describer, ok := h.(CapabilitiesDescriber); ok {
			p, err := DecodeConfig[cepp.DescribeCapabilitiesParams](msg.Params)
			if err != nil || p.Validate() != nil {
				return nil, cepp.ErrInvalidBody
			}
			res, err := describer.DescribeCapabilities(ctx, p)
			if err == nil && res.Validate() != nil {
				return nil, errors.New("invalid capability description")
			}
			return res, err
		}
	case cepp.MethodReadUsageDetail:
		if reader, ok := h.(UsageDetailReader); ok {
			p, err := DecodeConfig[cepp.UsageDetailParams](msg.Params)
			if err != nil || p.Validate() != nil {
				return nil, cepp.ErrInvalidBody
			}
			res, err := reader.ReadUsageDetail(ctx, p)
			if err == nil && (res.Validate() != nil || res.StepID != p.StepID || res.BaseUsage != p.BaseUsage) {
				return nil, errors.New("invalid or mismatched usage detail")
			}
			return res, err
		}
	case cepp.MethodVerifyFixtures:
		if fixtures, ok := h.(FixtureProvider); ok {
			return invoke(ctx, msg, fixtures.VerifyFixtures)
		}
	}
	return nil, errMethodNotFound
}

var errMethodNotFound = errors.New("method not found")

func invoke[P, R any](ctx context.Context, msg cepp.Message, fn func(context.Context, P) (R, error)) (R, error) {
	params, err := DecodeConfig[P](msg.Params)
	if err != nil {
		var zero R
		return zero, err
	}
	return fn(ctx, params)
}

func guarded[R any](fn func() (R, error)) (result R, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("handler panicked")
		}
	}()
	return fn()
}

func responseFrame(id int64, method cepp.Method, result any, err error) ([]byte, error) {
	if err == nil {
		if frame, frameErr := cepp.EncodeResultFor(id, method, result); frameErr == nil {
			return frame, nil
		}
	}
	rpcErr := cepp.RPCError{Code: cepp.RPCInternalError, Message: "Plugin handler failed."}
	switch {
	case errors.Is(err, cepp.ErrUnsupportedProtocol):
		rpcErr = cepp.RPCError{Code: cepp.RPCInvalidParams, Message: "Unsupported CEPP protocol version."}
	case errors.Is(err, cepp.ErrInvalidBody):
		rpcErr = cepp.RPCError{Code: cepp.RPCInvalidParams, Message: "Invalid method parameters."}
	case errors.Is(err, errMethodNotFound):
		rpcErr = cepp.RPCError{Code: cepp.RPCMethodNotFound, Message: "Method not found."}
	}
	return cepp.EncodeError(id, method, rpcErr)
}

func serveExecute(ctx context.Context, reader *cepp.Reader, w io.Writer, msg cepp.Message, h Handler) error {
	params, err := DecodeConfig[cepp.ExecuteRunParams](msg.Params)
	emitter := NewEventEmitter(w, auth.Redactor{})
	var result cepp.ExecuteRunResult
	if err == nil {
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		redactor, _ := auth.NewLaunchRedactor(params.LaunchEnv, "")
		emitter.SetRedactor(redactor)
		go func() {
			if err := WatchCancel(ctx, reader, params.StepID, cancel); err != nil {
				cancel(err)
			}
		}()
		result, err = guarded(func() (cepp.ExecuteRunResult, error) {
			return h.Execute(ctx, params, emitter)
		})
	}
	return emitter.Finish(msg.ID, result, err)
}

// Cancellation identifies the reason in an execute/cancel notification.
type Cancellation struct{ Reason cepp.CancelReason }

func (c Cancellation) Error() string { return string(c.Reason) }

// WatchCancel reads the execution stream until the matching cancel notification,
// EOF or a protocol error. Closing the input releases a blocked read.
func WatchCancel(ctx context.Context, reader *cepp.Reader, stepID string, cancel context.CancelCauseFunc) error {
	if ctx.Err() != nil {
		return nil
	}
	msg, err := reader.Read("")
	if err == io.EOF || ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return err
	}
	var params cepp.ExecuteCancelParams
	if msg.Method != cepp.MethodExecuteCancel || cepp.DecodeObject(msg.Params, &params) != nil || params.StepID != stepID {
		return cepp.ErrInvalidFrame
	}
	switch params.Reason {
	case cepp.CancelTimeout, cepp.CancelIdleTimeout, cepp.CancelContext:
		cancel(Cancellation{Reason: params.Reason})
		return nil
	default:
		return cepp.ErrInvalidBody
	}
}

// ErrStreamClosed indicates that the execution response has been finalized.
var ErrStreamClosed = errors.New("CEPP execution stream is closed")

// EventEmitter serializes execution events and the final response.
type EventEmitter struct {
	mu       sync.Mutex
	writer   io.Writer
	redactor auth.Redactor
	closed   bool
	err      error
}

// NewEventEmitter creates an emitter for a custom execute/run dispatch loop.
func NewEventEmitter(w io.Writer, redactor auth.Redactor) *EventEmitter {
	return &EventEmitter{writer: w, redactor: redactor}
}

// SetRedactor installs a redactor for subsequent events. Call it before emitting
// to include any auth values discovered while preparing the execution.
func (e *EventEmitter) SetRedactor(r auth.Redactor) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.redactor = r
}

// Emit writes an event unless the final response has already been finalized.
func (e *EventEmitter) Emit(event cepp.ExecuteEventParams) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrStreamClosed
	}
	if e.err != nil {
		return e.err
	}
	if !event.Kind.Valid() || event.EffectiveProgress && !event.Kind.ProgressEligible() {
		return cepp.ErrInvalidBody
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = cepp.Timestamp{Time: time.Now().UTC()}
	}
	event.Message = e.redactor.String(event.Message)
	event.RawType = e.redactor.String(event.RawType)
	frame, err := cepp.EncodeNotification(cepp.MethodExecuteEvent, event)
	if err != nil {
		return err
	}
	e.err = writeFrame(e.writer, frame)
	return e.err
}

func (e *EventEmitter) Log(message string) error {
	return e.Emit(cepp.ExecuteEventParams{Kind: cepp.EventLog, Message: message})
}

func (e *EventEmitter) Progress(message string) error {
	return e.Emit(cepp.ExecuteEventParams{Kind: cepp.EventProgress, Message: message, EffectiveProgress: true})
}

// Finish locks the stream, then writes its only final response.
func (e *EventEmitter) Finish(id int64, result cepp.ExecuteRunResult, handlerErr error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrStreamClosed
	}
	e.closed = true
	if e.err != nil {
		return e.err
	}
	if handlerErr == nil {
		handlerErr = result.ValidateOutcome()
	}
	frame, err := responseFrame(id, cepp.MethodExecuteRun, result, handlerErr)
	if err != nil {
		return err
	}
	return writeFrame(e.writer, frame)
}

func writeFrame(w io.Writer, frame []byte) error {
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

// Usage reports completed model messages without signaling engineering
// progress. Callers must still return the normal final usage receipt.
func (e *EventEmitter) Usage(p cepp.UsageProgress) error {
	if !p.Valid() {
		return cepp.ErrInvalidBody
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return e.Emit(cepp.ExecuteEventParams{Kind: cepp.EventDiagnostic, RawType: cepp.UsageProgressType, Message: string(data)})
}
