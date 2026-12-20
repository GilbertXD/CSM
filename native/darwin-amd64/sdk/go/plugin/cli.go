package plugin

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/process"
)

var ErrIdleTimeout = errors.New("target CLI idle timeout")

type Stream string

const (
	Stdout Stream = "stdout"
	Stderr Stream = "stderr"
)

// RunCLIOptions controls the target process and its redacted output. Callbacks
// run synchronously on the corresponding stream reader and can be invoked
// concurrently for different streams. They should return promptly. OnChunk
// receives an owned slice. OnLine receives bounded lines without their newline.
type RunCLIOptions struct {
	Path                              string
	Args                              []string
	Dir                               string
	Env                               []string
	Stdin                             io.Reader
	Timeout, IdleTimeout, GracePeriod time.Duration
	SeparateProcessGroup              bool
	StdoutLogPath, StderrLogPath      string
	MaxTailBytes, MaxLineBytes        int
	Redactor                          auth.Redactor
	OnChunk                           func(Stream, []byte)
	OnLine                            func(Stream, string)
}

// RunCLIResult contains the target exit status and tails of redacted output.
// Byte counts describe raw CLI output, before redaction.
type RunCLIResult struct {
	ExitCode                         int
	Duration                         time.Duration
	StdoutBytes, StderrBytes         int64
	StdoutTail, StderrTail           string
	StdoutTruncated, StderrTruncated bool
}

type cliPipe struct {
	read, write *os.File
}

func newCLIPipe() (cliPipe, error) {
	r, w, err := os.Pipe()
	return cliPipe{r, w}, err
}

// RunCLI forwards the inherited CEPP lock as Unix FD 3 or a Windows handle.
// On Unix the default leaves group cleanup to the host. SeparateProcessGroup
// gives the CLI a dedicated group. On Windows the CLI gets a nested job.
func RunCLI(ctx context.Context, opts RunCLIOptions) (result RunCLIResult, err error) {
	result.ExitCode = -1
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	if ctx.Err() != nil {
		return result, context.Cause(ctx)
	}
	if opts.StdoutLogPath != "" && opts.StderrLogPath != "" {
		overlap, err := isolation.PathOverlaps(opts.StdoutLogPath, opts.StderrLogPath)
		if err != nil {
			return result, err
		}
		if overlap {
			return result, errors.New("stdout and stderr require distinct log paths")
		}
	}
	if opts.MaxTailBytes <= 0 {
		opts.MaxTailBytes = 64 << 10
	}
	if opts.MaxLineBytes <= 0 {
		opts.MaxLineBytes = 64 << 10
	}
	if opts.GracePeriod <= 0 {
		opts.GracePeriod = 500 * time.Millisecond
	}
	stdout, err := openCLIStream(opts.StdoutLogPath, Stdout, opts)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, stdout.close()) }()
	stderr, err := openCLIStream(opts.StderrLogPath, Stderr, opts)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, stderr.close()) }()

	cmd := exec.Command(opts.Path, opts.Args...)
	cmd.Dir, cmd.Env = opts.Dir, opts.Env
	cmd.Stdout, cmd.Stderr = stdout.pipe.write, stderr.pipe.write
	lock, ok := InheritedLockFD()
	if ok {
		defer lock.Close()
	}
	var input cliPipe
	switch stdin := opts.Stdin.(type) {
	case nil:
	case *os.File:
		cmd.Stdin = stdin
	default:
		input, err = newCLIPipe()
		if err != nil {
			return result, err
		}
		defer input.read.Close()
		defer input.write.Close()
		cmd.Stdin = input.read
	}
	started := time.Now()
	if ctx.Err() != nil {
		return result, context.Cause(ctx)
	}
	group, err := process.Start(cmd, lock, opts.SeparateProcessGroup)
	if err != nil {
		return result, err
	}
	defer group.Close()
	_ = stdout.pipe.write.Close()
	_ = stderr.pipe.write.Close()
	if input.read != nil {
		_ = input.read.Close()
		// The caller owns Stdin and can close an input reader that blocks.
		go func() {
			defer input.write.Close()
			_, _ = io.Copy(input.write, opts.Stdin)
		}()
	}
	var lastActivity atomic.Int64
	done := make(chan error, 3)
	go func() { done <- stdout.consume(started, &lastActivity) }()
	go func() { done <- stderr.consume(started, &lastActivity) }()
	go func() {
		err := cmd.Wait()
		if runtime.GOOS == "windows" {
			// A descendant can retain the output pipes after the CLI exits.
			// Finish its private job before waiting for both readers to see EOF.
			err = errors.Join(err, group.Kill())
		}
		done <- err
	}()
	err = waitCLI(ctx, group, started, &lastActivity, opts, done, func() {
		_ = stdout.pipe.read.Close()
		_ = stderr.pipe.read.Close()
	})
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	result.Duration = time.Since(started)
	result.StdoutBytes, result.StderrBytes = stdout.rawBytes, stderr.rawBytes
	result.StdoutTail, result.StderrTail = string(stdout.tail), string(stderr.tail)
	result.StdoutTruncated, result.StderrTruncated = stdout.truncated, stderr.truncated
	return result, err
}

func waitCLI(ctx context.Context, group *process.Group, started time.Time, lastActivity *atomic.Int64, opts RunCLIOptions, done <-chan error, closeOutput func()) error {
	var idle, grace *time.Timer
	var idleC, graceC <-chan time.Time
	if opts.IdleTimeout > 0 {
		idle = time.NewTimer(opts.IdleTimeout)
		defer idle.Stop()
		idleC = idle.C
	}
	var runErr, stopErr error
	ctxDone := ctx.Done()
	stop := func(err error) {
		if stopErr != nil {
			return
		}
		stopErr = err
		ctxDone, idleC = nil, nil
		_ = group.Interrupt()
		grace = time.NewTimer(opts.GracePeriod)
		graceC = grace.C
	}
	defer func() {
		if grace != nil {
			grace.Stop()
		}
	}()
	for remaining := 3; remaining > 0 || graceC != nil; {
		if remaining == 0 && group.Drained() {
			break
		}
		select {
		case err := <-done:
			remaining--
			runErr = errors.Join(runErr, err)
			var exit *exec.ExitError
			if err != nil && !errors.As(err, &exit) {
				stop(err)
			}
		case <-ctxDone:
			stop(context.Cause(ctx))
		case <-idleC:
			quiet := time.Since(started) - time.Duration(lastActivity.Load())
			if quiet >= opts.IdleTimeout {
				stop(ErrIdleTimeout)
			} else {
				idle.Reset(opts.IdleTimeout - quiet)
			}
		case <-graceC:
			graceC = nil
			_ = group.Kill()
			closeOutput()
		}
	}
	if stopErr == nil && ctx.Err() != nil {
		stopErr = context.Cause(ctx)
	}
	return errors.Join(stopErr, runErr)
}
