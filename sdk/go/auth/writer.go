package auth

import (
	"bytes"
	"errors"
	"io"
	"sync"
)

const replacement = "[REDACTED]"

// ErrWriterClosed indicates a write after Close.
var ErrWriterClosed = errors.New("redacting writer is closed")

// RedactingWriter replaces exact literal substrings, including matches split
// across writes. At each position the longest match wins. Encoded or escaped
// variants (including base64 and URL encodings) require separate registration.
// The writer retains only trailing bytes that could start an unfinished match.
// Call Flush or Close, typically via defer, to emit trailing bytes on success
// or error. Flush ends the current segment, so flush only at boundaries that
// cannot bisect a secret. Close leaves the underlying writer open. A downstream
// error is terminal. Calls to Write, Flush and Close are serialized.
type RedactingWriter struct {
	mu       sync.Mutex
	dst      io.Writer
	redactor Redactor
	tail     []byte
	closed   bool
	err      error
}

// NewRedactingWriter wraps dst with streaming redaction.
func NewRedactingWriter(dst io.Writer, r Redactor) *RedactingWriter {
	return &RedactingWriter{dst: dst, redactor: r}
}

func (w *RedactingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, ErrWriterClosed
	}
	if w.err != nil {
		return 0, w.err
	}
	if w.redactor.maxSecretLen == 0 {
		return w.write(p)
	}
	const blockSize = 32 << 10
	written := 0
	for len(p) > 0 {
		size := min(len(p), blockSize)
		w.tail = append(w.tail, p[:size]...)
		if err := w.drain(w.safeLimit()); err != nil {
			return written, err
		}
		p = p[size:]
		written += size
	}
	return written, nil
}

func (w *RedactingWriter) safeLimit() int {
	for i := max(0, len(w.tail)-w.redactor.maxSecretLen+1); i < len(w.tail); i++ {
		suffix := w.tail[i:]
		for _, secret := range w.redactor.matches[suffix[0]] {
			if len(secret) <= len(suffix) {
				break
			}
			if bytes.HasPrefix([]byte(secret), suffix) {
				return i
			}
		}
	}
	return len(w.tail)
}

func (w *RedactingWriter) drain(limit int) error {
	if w.err != nil {
		return w.err
	}
	if limit == 0 {
		return nil
	}
	var output bytes.Buffer
	i := 0
	for i < limit {
		var match string
		for _, secret := range w.redactor.matches[w.tail[i]] {
			if bytes.HasPrefix(w.tail[i:], []byte(secret)) {
				match = secret
				break
			}
		}
		if match == "" {
			output.WriteByte(w.tail[i])
			i++
		} else {
			output.WriteString(replacement)
			i += len(match)
		}
	}
	w.tail = w.tail[:copy(w.tail, w.tail[i:])]
	_, err := w.write(output.Bytes())
	return err
}

func (w *RedactingWriter) write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func (w *RedactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drain(len(w.tail))
}

func (w *RedactingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return w.drain(len(w.tail))
}
