package cepp

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestEncodeServerReplies(t *testing.T) {
	body := json.RawMessage(`{"message":"one\ntwo"}`)
	result, err := EncodeResult(uint32(19), body)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := NewReader(bytes.NewReader(result)).Read(MethodHandshake)
	if err != nil || reply.ID != 19 || !bytes.Equal(reply.Result, body) {
		t.Fatalf("result frame: %s (%v)", result, err)
	}
	for _, tc := range []struct {
		id   any
		want int64
		code RPCErrorCode
	}{
		{nil, 0, RPCParseError},
		{int64(math.MaxInt64), math.MaxInt64, RPCMethodNotFound},
	} {
		frame, err := EncodeRPCError(tc.id, int(tc.code), "line one\nline two")
		if err != nil {
			t.Fatal(err)
		}
		reply, err := NewReader(bytes.NewReader(frame)).Read(MethodHandshake)
		if err != nil || reply.ID != tc.want || reply.Error == nil ||
			reply.Error.Code != tc.code || reply.Error.Message != "line one\nline two" {
			t.Fatalf("RPC error frame: %s (%v)", frame, err)
		}
	}
}

func TestEncodeRejectsMalformedServerReplies(t *testing.T) {
	result := struct{}{}
	for _, id := range []any{0, -1, "1", 1.25, true, math.Inf(1), uint64(math.MaxInt64) + 1} {
		if _, err := EncodeResult(id, result); !errors.Is(err, ErrInvalidFrame) {
			t.Errorf("EncodeResult ID %v: %v", id, err)
		}
		if _, err := EncodeRPCError(id, int(RPCInvalidRequest), "invalid request"); !errors.Is(err, ErrInvalidFrame) {
			t.Errorf("EncodeRPCError ID %v: %v", id, err)
		}
	}
	if _, err := EncodeResult(nil, result); !errors.Is(err, ErrInvalidFrame) {
		t.Errorf("nil result ID: %v", err)
	}
	for _, body := range []any{nil, []string{"item"}, json.RawMessage(`{"a":`), json.RawMessage(`{"a":1,"a":2}`)} {
		if _, err := EncodeResult(1, body); !errors.Is(err, ErrInvalidBody) {
			t.Errorf("EncodeResult body %q: %v", body, err)
		}
	}
	for _, tc := range []struct {
		id      any
		code    int
		message string
	}{
		{1, 123, "unknown code"},
		{nil, int(RPCMethodNotFound), "needs ID"},
		{1, int(RPCInvalidRequest), ""},
	} {
		if _, err := EncodeRPCError(tc.id, tc.code, tc.message); !errors.Is(err, ErrInvalidFrame) {
			t.Errorf("EncodeRPCError %+v: %v", tc, err)
		}
	}
}

func TestEncodeServerReplyLimits(t *testing.T) {
	body := map[string]string{"text": strings.Repeat("x", MaxControlFrameBytes)}
	if _, err := EncodeResult(1, body); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized control result: %v", err)
	}
	if _, err := EncodeRPCError(1, int(RPCInternalError), body["text"]); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized control error: %v", err)
	}
	execute, err := EncodeResultFor(1, MethodExecuteRun, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewReader(bytes.NewReader(execute)).Read(MethodExecuteRun); err != nil {
		t.Fatalf("execute result within its frame limit: %v", err)
	}
}
