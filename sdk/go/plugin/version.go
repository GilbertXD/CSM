package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const (
	probeTimeout     = 3 * time.Second
	probeOutputLimit = 8 << 10
	probeRawLimit    = 256
)

// ProbeBinaryVersion identifies an executable and probes its version from
// stdout in an isolated temporary directory.
func ProbeBinaryVersion(ctx context.Context, binaryPath string, args []string, extract func(string) string) cepp.ProbeVersionResult {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	var report cepp.ProbeVersionResult
	fail := func(reason string) cepp.ProbeVersionResult {
		report.ProbeError = reason
		return report
	}
	if err := ctx.Err(); err != nil {
		return fail(probeContextReason(err))
	}
	if !strings.ContainsRune(binaryPath, filepath.Separator) {
		found, err := exec.LookPath(binaryPath)
		if err != nil {
			return fail("CLI version probe could not find the executable.")
		}
		binaryPath = found
	}
	absolute, err := filepath.Abs(binaryPath)
	if err != nil {
		return fail("CLI version probe could not resolve the executable path.")
	}
	path, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return fail("CLI version probe could not resolve the executable path.")
	}
	report.BinaryPath = path
	report.BinarySHA256, err = hashExecutable(ctx, path)
	if ctx.Err() != nil {
		return fail(probeContextReason(ctx.Err()))
	}
	if err != nil {
		return fail("CLI version probe could not hash a regular executable file.")
	}

	dir, err := os.MkdirTemp("", "csm-cli-version-")
	if err != nil {
		return fail("CLI version probe could not create its temporary directory.")
	}
	defer os.RemoveAll(dir)
	if err := os.Mkdir(filepath.Join(dir, "tmp"), 0o700); err != nil {
		return fail("CLI version probe could not create its temporary directory.")
	}
	output, reason := runVersionProbe(ctx, absolute, args, dir)
	if reason != "" {
		return fail(reason)
	}
	if !utf8.Valid(output) || extract == nil {
		return fail("CLI version probe returned no valid semantic version.")
	}
	raw := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) && unicode.IsControl(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, string(output)))
	version, err := cepp.ParseSemVer(extract(raw))
	if err != nil || raw == "" {
		return fail("CLI version probe returned no valid semantic version.")
	}
	if ctx.Err() != nil {
		return fail(probeContextReason(ctx.Err()))
	}
	if len(raw) > probeRawLimit {
		end := probeRawLimit
		for !utf8.RuneStart(raw[end]) {
			end--
		}
		raw = raw[:end]
	}
	report.Raw, report.Normalized, report.ProbeOK = raw, version.String(), true
	return report
}

type probeReader struct {
	ctx context.Context
	io.Reader
}

func (r probeReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func hashExecutable(ctx context.Context, path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", errors.New("expected a regular executable file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, probeReader{ctx: ctx, Reader: file}); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func runVersionProbe(ctx context.Context, path string, args []string, dir string) ([]byte, string) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, "CLI version probe could not open its output pipe."
	}
	defer reader.Close()

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout = writer
	cmd.Dir = dir
	cmd.Env = isolation.BuildMinimalEnv(dir, filepath.Join(dir, "tmp"), nil)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Own cancellation through both process exit and output collection.
	// A descendant can hold stdout open after the group leader exits.
	cmd.Cancel = nil
	err = cmd.Start()
	writer.Close()
	if ctx.Err() != nil && err != nil {
		return nil, probeContextReason(ctx.Err())
	}
	if err != nil {
		return nil, "CLI version probe could not start the executable."
	}
	killGroup := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		killGroup()
		reader.Close()
	})
	output, readErr := io.ReadAll(io.LimitReader(reader, probeOutputLimit+1))
	if readErr != nil || len(output) > probeOutputLimit {
		killGroup()
	}
	waitErr := cmd.Wait()
	if !stop() {
		<-done
	}
	switch {
	case ctx.Err() != nil:
		return nil, probeContextReason(ctx.Err())
	case len(output) > probeOutputLimit:
		return nil, "CLI version probe exceeded its output limit."
	case readErr != nil:
		return nil, "CLI version probe could not read its output."
	case waitErr != nil:
		return nil, "CLI version command exited unsuccessfully."
	default:
		return output, ""
	}
}

func probeContextReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "CLI version probe timed out."
	}
	return "CLI version probe was canceled."
}
