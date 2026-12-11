package plugin

import (
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/auth"
)

type cliStream struct {
	pipe       cliPipe
	file       *os.File
	redacting  *auth.RedactingWriter
	kind       Stream
	opts       RunCLIOptions
	rawBytes   int64
	tail, line []byte
	truncated  bool
}

func openCLIStream(path string, kind Stream, opts RunCLIOptions) (*cliStream, error) {
	pipe, err := newCLIPipe()
	if err != nil {
		return nil, err
	}
	stream := &cliStream{pipe: pipe, kind: kind, opts: opts}
	if path != "" {
		stream.file, err = openCLILog(path)
		if err != nil {
			_ = stream.close()
			return nil, err
		}
	}
	stream.redacting = auth.NewRedactingWriter(stream, opts.Redactor)
	return stream, nil
}

func openCLILog(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.Mode().IsRegular() || stat.Nlink != 1 {
			err = errors.New("CLI log must be a single-link regular file")
		}
	}
	if err == nil {
		err = file.Chmod(0o600)
	}
	if err == nil {
		err = file.Truncate(0)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (s *cliStream) close() error {
	_ = s.pipe.read.Close()
	_ = s.pipe.write.Close()
	if s.file != nil {
		return s.file.Close()
	}
	return nil
}

func (s *cliStream) consume(started time.Time, activity *atomic.Int64) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("target CLI output callback panicked")
		}
	}()
	defer func() {
		err = errors.Join(err, s.redacting.Close())
		if s.opts.OnLine != nil && len(s.line) != 0 {
			s.opts.OnLine(s.kind, string(s.line))
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := s.pipe.read.Read(buf)
		if n != 0 {
			// Concurrent readers must not move the activity timestamp backwards.
			now := int64(time.Since(started))
			for old := activity.Load(); now > old && !activity.CompareAndSwap(old, now); old = activity.Load() {
			}
			s.rawBytes += int64(n)
			if _, writeErr := s.redacting.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF || errors.Is(err, os.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (s *cliStream) Write(p []byte) (int, error) {
	if s.file != nil {
		n, err := s.file.Write(p)
		if err != nil || n != len(p) {
			return n, err
		}
	}
	limit := s.opts.MaxTailBytes
	if len(p) >= limit {
		s.truncated = s.truncated || len(s.tail)+len(p) > limit
		s.tail = append(s.tail[:0], p[len(p)-limit:]...)
	} else {
		overflow := max(0, len(s.tail)+len(p)-limit)
		s.truncated = s.truncated || overflow > 0
		s.tail = append(s.tail[:copy(s.tail, s.tail[overflow:])], p...)
	}
	if s.opts.OnChunk != nil {
		s.opts.OnChunk(s.kind, slices.Clone(p))
	}
	if s.opts.OnLine != nil {
		s.writeLines(p)
	}
	return len(p), nil
}

func (s *cliStream) writeLines(p []byte) {
	for len(p) > 0 {
		line, rest, found := bytes.Cut(p, []byte{'\n'})
		s.line = append(s.line, line[:min(len(line), s.opts.MaxLineBytes-len(s.line))]...)
		if !found {
			return
		}
		s.opts.OnLine(s.kind, string(bytes.TrimSuffix(s.line, []byte{'\r'})))
		s.line = s.line[:0]
		p = rest
	}
}
