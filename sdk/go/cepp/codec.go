package cepp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"strconv"
)

// Message is an envelope whose method-specific objects are decoded separately.
// A zero ID represents an ID-free notification or an uncorrelated RPC error.
type Message struct {
	ID     int64
	Method Method
	Params json.RawMessage
	Result json.RawMessage
	Error  *RPCError
}

// Raw fields distinguish an omitted member from an explicit JSON null.
type envelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitzero"`
	Method  json.RawMessage `json:"method,omitzero"`
	Params  json.RawMessage `json:"params,omitzero"`
	Result  json.RawMessage `json:"result,omitzero"`
	Error   json.RawMessage `json:"error,omitzero"`
}

// DecodeObject decodes a single JSON object into a method-specific DTO. The
// error deliberately omits input data and field names supplied by the peer.
func DecodeObject(data []byte, out any) error {
	if jsontext.Value(data).Kind() != '{' || jsonv2.Unmarshal(data, out, jsonv2.RejectUnknownMembers(true)) != nil {
		return ErrInvalidBody
	}
	return nil
}

func frameLimit(method Method) int {
	if method == MethodExecuteRun {
		return MaxExecuteFrameBytes
	}
	return MaxControlFrameBytes
}

func (m Method) isNotification() bool {
	return m == MethodExecuteEvent || m == MethodExecuteCancel
}

// DecodeFrame checks an NDJSON payload without its terminating LF. responseTo
// identifies the pending method for replies, which carry only the request ID.
func DecodeFrame(frame []byte, responseTo Method) (Message, error) {
	ceiling := MaxExecuteFrameBytes
	if responseTo != "" {
		ceiling = frameLimit(responseTo)
	}
	if len(frame) > ceiling {
		return Message{}, ErrFrameTooLarge
	}
	var wire envelope
	if bytes.IndexAny(frame, "\r\n") >= 0 || DecodeObject(frame, &wire) != nil || wire.JSONRPC != JSONRPCVersion {
		return Message{}, ErrInvalidFrame
	}
	if wire.Method != nil {
		return decodeInvocation(wire, len(frame))
	}
	if len(frame) > frameLimit(responseTo) {
		return Message{}, ErrFrameTooLarge
	}
	return decodeReply(wire)
}

func decodeInvocation(wire envelope, size int) (Message, error) {
	var m Message
	if jsonv2.Unmarshal(wire.Method, &m.Method) != nil || m.Method == "" || wire.Result != nil || wire.Error != nil ||
		jsontext.Value(wire.Params).Kind() != '{' {
		return Message{}, ErrInvalidFrame
	}
	if size > frameLimit(m.Method) {
		return Message{}, ErrFrameTooLarge
	}
	if m.Method.isNotification() {
		if wire.ID != nil {
			return Message{}, ErrInvalidFrame
		}
	} else if jsonv2.Unmarshal(wire.ID, &m.ID) != nil || m.ID <= 0 {
		return Message{}, ErrInvalidFrame
	}
	m.Params = wire.Params
	return m, nil
}

func decodeReply(wire envelope) (Message, error) {
	var m Message
	if wire.Params != nil || wire.ID == nil || (wire.Result == nil) == (wire.Error == nil) {
		return Message{}, ErrInvalidFrame
	}
	if jsontext.Value(wire.ID).Kind() != 'n' {
		if jsonv2.Unmarshal(wire.ID, &m.ID) != nil || m.ID <= 0 {
			return Message{}, ErrInvalidFrame
		}
	}
	if wire.Error != nil {
		var rpcErr RPCError
		if DecodeObject(wire.Error, &rpcErr) != nil || !rpcErr.valid(m.ID) {
			return Message{}, ErrInvalidFrame
		}
		m.Error = &rpcErr
	} else {
		if m.ID == 0 || jsontext.Value(wire.Result).Kind() != '{' {
			return Message{}, ErrInvalidFrame
		}
		m.Result = wire.Result
	}
	return m, nil
}

// Reader bounds each frame before decoding. Once Read returns a protocol or
// framing error, the caller must close the connection.
type Reader struct {
	reader *bufio.Reader
}

func NewReader(r io.Reader) *Reader {
	return &Reader{reader: bufio.NewReaderSize(r, 32<<10)}
}

// Read expects responses to responseTo, or accepts an initial invocation when
// responseTo is empty. An execution stream can also carry control-size events.
func (r *Reader) Read(responseTo Method) (Message, error) {
	limit := MaxExecuteFrameBytes
	if responseTo != "" {
		limit = frameLimit(responseTo)
	}
	var frame []byte
	for {
		part, err := r.reader.ReadSlice('\n')
		if err == nil {
			part = part[:len(part)-1]
		}
		if len(part) > limit-len(frame) {
			return Message{}, ErrFrameTooLarge
		}
		if err == nil && frame == nil {
			return DecodeFrame(part, responseTo)
		}
		frame = append(frame, part...)
		switch err {
		case nil:
			return DecodeFrame(frame, responseTo)
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if len(frame) != 0 {
				return Message{}, ErrTruncatedFrame
			}
		}
		return Message{}, err
	}
}

func EncodeRequest(id int64, method Method, params any) ([]byte, error) {
	if id <= 0 || method == "" || method.isNotification() {
		return nil, ErrInvalidFrame
	}
	return encodeInvocation(strconv.AppendInt(nil, id, 10), method, params)
}

func EncodeNotification(method Method, params any) ([]byte, error) {
	if !method.isNotification() {
		return nil, ErrInvalidFrame
	}
	return encodeInvocation(nil, method, params)
}

func encodeInvocation(id json.RawMessage, method Method, params any) ([]byte, error) {
	name, err := jsonv2.Marshal(method)
	if err != nil {
		return nil, ErrInvalidFrame
	}
	body, err := encodeObject(params)
	if err != nil {
		return nil, err
	}
	return encodeFrame(envelope{ID: id, Method: name, Params: body}, method)
}

// EncodeResult encodes an object reply with a positive integer ID under the
// control frame limit. Use EncodeResultFor when replying to execute/run.
func EncodeResult(id any, result any) ([]byte, error) {
	number, err := replyID(id)
	if err != nil {
		return nil, err
	}
	return encodeResult(number, "", result)
}

// EncodeResultFor encodes an object reply using the pending method's limit.
func EncodeResultFor(id int64, responseTo Method, result any) ([]byte, error) {
	if id <= 0 || responseTo == "" || responseTo.isNotification() {
		return nil, ErrInvalidFrame
	}
	return encodeResult(id, responseTo, result)
}

func encodeResult(id int64, responseTo Method, result any) ([]byte, error) {
	body, err := encodeObject(result)
	if err != nil {
		return nil, err
	}
	return encodeFrame(envelope{ID: strconv.AppendInt(nil, id, 10), Result: body}, responseTo)
}

// EncodeRPCError encodes a control-size error reply. A nil ID is allowed for
// parse and invalid-request errors, which can be uncorrelated.
func EncodeRPCError(id any, code int, message string) ([]byte, error) {
	var number int64
	var err error
	if id != nil {
		number, err = replyID(id)
		if err != nil {
			return nil, err
		}
	}
	return encodeError(number, "", RPCError{Code: RPCErrorCode(code), Message: message})
}

// EncodeError encodes an error reply using the pending method's limit.
// An ID of zero denotes an uncorrelated error.
func EncodeError(id int64, responseTo Method, rpcErr RPCError) ([]byte, error) {
	if (id > 0 && responseTo == "") || responseTo.isNotification() {
		return nil, ErrInvalidFrame
	}
	return encodeError(id, responseTo, rpcErr)
}

func encodeError(id int64, responseTo Method, rpcErr RPCError) ([]byte, error) {
	if !rpcErr.valid(id) {
		return nil, ErrInvalidFrame
	}
	rawID := json.RawMessage("null")
	if id > 0 {
		rawID = strconv.AppendInt(nil, id, 10)
	}
	body, err := encodeObject(rpcErr)
	if err != nil {
		return nil, err
	}
	return encodeFrame(envelope{ID: rawID, Error: body}, responseTo)
}

func replyID(id any) (int64, error) {
	data, err := jsonv2.Marshal(id)
	if err != nil {
		return 0, ErrInvalidFrame
	}
	var number int64
	if jsonv2.Unmarshal(data, &number) != nil || number <= 0 {
		return 0, ErrInvalidFrame
	}
	return number, nil
}

func encodeObject(value any) (json.RawMessage, error) {
	data, err := jsonv2.Marshal(value, jsonv2.Deterministic(true))
	if err != nil || jsontext.Value(data).Kind() != '{' {
		return nil, ErrInvalidBody
	}
	return data, nil
}

func encodeFrame(wire envelope, method Method) ([]byte, error) {
	wire.JSONRPC = JSONRPCVersion
	data, err := jsonv2.Marshal(wire)
	if err != nil || bytes.IndexAny(data, "\r\n") >= 0 {
		return nil, ErrInvalidFrame
	}
	if len(data) > frameLimit(method) {
		return nil, ErrFrameTooLarge
	}
	return append(data, '\n'), nil
}
