package auth_test

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestRedactingWriterChunkBoundaries(t *testing.T) {
	r := auth.NewRedactorForValues([]string{"tok", "token", "token_12345", "aba", "bab", "12345more", "[]", "first\nsecond", "first\nsecond\nthird"})
	input := "tok token token_12345 token_12345more ababa bababa [] first\nsecond\nthird first\nsecond partial toke"
	want := r.String(input)
	for width := 1; width <= len(input); width++ {
		var buf bytes.Buffer
		w := auth.NewRedactingWriter(&buf, r)
		for offset := 0; offset < len(input); offset += width {
			chunk := input[offset:min(offset+width, len(input))]
			if n, err := io.WriteString(w, chunk); n != len(chunk) || err != nil {
				t.Fatalf("write: %d %v", n, err)
			}
		}
		if buf.String() == want {
			t.Fatal("expected outstanding trailing bytes")
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(); err != nil || buf.String() != want {
			t.Fatalf("width %d: got %q want %q, flush %v", width, buf.String(), want, err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, "after"); !errors.Is(err, auth.ErrWriterClosed) {
			t.Fatalf("write after close: %v", err)
		}
	}
}

func TestRedactingWriterDeliversJSONLImmediately(t *testing.T) {
	secret := "eyJ" + strings.Repeat("x", 2045)
	line := `{"kind":"progress","text":"` + strings.Repeat("z", 30) + "\"}\n"
	if len(line) != 60 {
		t.Fatalf("expected a 60-byte JSONL line, got %d bytes", len(line))
	}
	var dst bytes.Buffer
	w := auth.NewRedactingWriter(&dst, auth.NewRedactorForValues([]string{secret}))
	if n, err := io.WriteString(w, line); err != nil || n != len(line) || dst.String() != line {
		t.Fatalf("JSONL delivery: wrote %d, output %q, error %v", n, dst.String(), err)
	}
	if _, err := io.WriteString(w, secret[:1024]); err != nil || dst.String() != line {
		t.Fatalf("credential prefix escaped redaction: output size %d, error %v", dst.Len(), err)
	}
	if _, err := io.WriteString(w, secret[1024:]); err != nil || dst.String() != line+"[REDACTED]" {
		t.Fatalf("completed credential was buffered or exposed: output size %d, error %v", dst.Len(), err)
	}
}

func TestRedactingWriterRandomChunks(t *testing.T) {
	rng := rand.New(rand.NewSource(29))
	randomText := func(size int) string {
		const alphabet = "abcz\n\x00"
		data := make([]byte, size)
		for i := range data {
			data[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(data)
	}
	for range 600 {
		secrets := make([]string, rng.Intn(16))
		var input strings.Builder
		for i := range secrets {
			secrets[i] = randomText(rng.Intn(24))
			input.WriteString(randomText(rng.Intn(35)))
			input.WriteString(secrets[i])
		}
		input.WriteString(randomText(rng.Intn(50)))
		checkStreamingRedaction(t, secrets, input.String(), func() int { return 1 + rng.Intn(40) })
	}
}

func FuzzRedactingWriter(f *testing.F) {
	f.Add("ab", "abc\nabc", "bc", "ababc\nabc bc ab", []byte{0, 2, 1})
	f.Add("\x00\xff", "\x00", "\xff\n", "\x00\xff\n\x00", []byte{0})
	f.Add("", "", "", "unchanged", []byte{})
	f.Fuzz(func(t *testing.T, first, second, third, input string, cuts []byte) {
		i := 0
		checkStreamingRedaction(t, []string{first, second, third}, input, func() int {
			if len(cuts) == 0 {
				return max(1, len(input))
			}
			width := 1 + int(cuts[i%len(cuts)])
			i++
			return width
		})
	})
}

func checkStreamingRedaction(t *testing.T, secrets []string, input string, nextWidth func() int) {
	t.Helper()
	r := auth.NewRedactorForValues(secrets)
	var output bytes.Buffer
	w := auth.NewRedactingWriter(&output, r)
	for offset := 0; offset < len(input); {
		end := min(offset+nextWidth(), len(input))
		if n, err := io.WriteString(w, input[offset:end]); err != nil || n != end-offset {
			t.Fatalf("write returned %d, %v", n, err)
		}
		offset = end
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if want := r.String(input); output.String() != want {
		t.Fatalf("streamed %q, want %q", output.String(), want)
	}
}

type brokenWriter struct {
	calls int
	err   error
}

func (b *brokenWriter) Write(_ []byte) (int, error) {
	b.calls++
	return 0, b.err
}

func TestRedactingWriterFailureAndConcurrentClose(t *testing.T) {
	for _, failure := range []error{io.ErrUnexpectedEOF, nil} {
		dst := &brokenWriter{err: failure}
		w := auth.NewRedactingWriter(dst, auth.NewRedactorForValues([]string{"credential"}))
		if _, err := io.WriteString(w, "cred"); err != nil {
			t.Fatal(err)
		}
		want := failure
		if want == nil {
			want = io.ErrShortWrite
		}
		for _, err := range []error{w.Close(), w.Flush(), w.Close()} {
			if !errors.Is(err, want) {
				t.Fatalf("sticky downstream error: %v", err)
			}
		}
		if dst.calls != 1 {
			t.Fatalf("downstream retries after error: %d", dst.calls)
		}
	}
	var buf bytes.Buffer
	w := auth.NewRedactingWriter(&buf, auth.NewRedactorForValues([]string{"credential"}))
	var writers sync.WaitGroup
	for range 20 {
		writers.Go(func() {
			for range 100 {
				if _, err := io.WriteString(w, "credential "); err != nil && !errors.Is(err, auth.ErrWriterClosed) {
					t.Error(err)
				}
			}
		})
		writers.Go(func() {
			if err := w.Flush(); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != strings.Repeat("[REDACTED] ", 2000) {
		t.Fatalf("unexpected concurrent output of %d bytes", len(got))
	}
	writers.Go(func() { _ = w.Close() })
	writers.Go(func() { _, _ = io.WriteString(w, "credential") })
	writers.Go(func() { _ = w.Flush() })
	writers.Wait()
}

func TestLaunchRedactorProxyExemptionsAndJSONOptions(t *testing.T) {
	source := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(source, []byte(`{"auth_mode":"device","token":"private-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const (
		clean = "http://proxy.example:3128"
		dirty = "https://user:pass@proxy.example:3128"
	)
	env := map[string]string{"HTTP_PROXY": clean, "https_proxy": dirty, "NO_PROXY": "localhost", "Http_Proxy": "not-standard"}
	redactor, err := auth.NewLaunchRedactorWithOptions(env, source, isolation.SecretExtractOptions{ExcludeJSONPaths: []string{"auth_mode"}})
	if err != nil {
		t.Fatal(err)
	}
	input := clean + " " + dirty + " localhost not-standard device private-token"
	if got, want := redactor.String(input), clean+" [REDACTED] localhost [REDACTED] device [REDACTED]"; got != want {
		t.Fatalf("launch redaction: %q, want %q", got, want)
	}
	defaultRedactor, err := auth.NewLaunchRedactor(env, source, clean)
	if err != nil || defaultRedactor.String(clean+" device") != "[REDACTED] [REDACTED]" {
		t.Fatalf("default redactor omitted a registered secret: %v", err)
	}
}

func TestAgentOutputAndAuthFiles(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "auth.json")
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(source, `{"session":{"token":"secret"}}`)
	r, err := auth.NewLaunchRedactor(map[string]string{"PIN": "12345"}, source, "extra")
	if err != nil {
		t.Fatal(err)
	}
	out := r.AgentOutput(cepp.AgentOutput{Text: "extra secret", Structured: []byte(`{"secret":["secret",12345]}`)})
	if out.Text != "[REDACTED] [REDACTED]" || string(out.Structured) != `{"[REDACTED]":["[REDACTED]","[REDACTED]"]}` {
		t.Fatalf("unexpected redaction: %+v", out)
	}
	for _, data := range []string{`{"secret":1,"extra":2}`, `{"x":1,"x":2}`, `{} {}`, `{"x":"\ud800"}`} {
		if out := r.AgentOutput(cepp.AgentOutput{Structured: []byte(data)}); out.Structured != nil {
			t.Fatalf("ambiguous data survived: %q", out.Structured)
		}
	}
	destination := filepath.Join(dir, "staged.json")
	var results [16]bool
	var stage sync.WaitGroup
	for i := range results {
		stage.Go(func() {
			var err error
			results[i], err = auth.StageAuthFileIfMissing(source, destination)
			if err != nil {
				t.Error(err)
			}
		})
	}
	stage.Wait()
	if n := len(slices.DeleteFunc(results[:], func(staged bool) bool { return !staged })); n != 1 {
		t.Fatalf("staging succeeded %d times", n)
	}
	write(destination, `{"token":"refreshed"}`)
	if staged, err := auth.StageAuthFileIfMissing(source, destination); staged || err != nil {
		t.Fatalf("refreshed destination: %t %v", staged, err)
	}
	if data, err := auth.ReadAuthFile(destination); err != nil || string(data) != `{"token":"refreshed"}` {
		t.Fatalf("refreshed state: %q %v", data, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(source, link); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.ReadAuthFile(link); err == nil {
		t.Fatal("read followed symlink")
	}
	dotenv := filepath.Join(dir, ".env")
	values, err := auth.FilterDotEnv([]byte("export KEEP=\"one\\ntwo\"\nIGNORE=removed"), []string{"KEEP"})
	if err != nil || len(values) != 1 {
		t.Fatalf("dotenv: %v %v", values, err)
	}
	if err := auth.WriteFilteredDotEnv(dotenv, values); err != nil {
		t.Fatal(err)
	}
	raw, err := auth.ReadAuthFile(dotenv)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := auth.FilterDotEnv(raw, []string{"KEEP"})
	if err != nil || roundTrip["KEEP"] != "one\ntwo" {
		t.Fatalf("round-trip: %v %v", roundTrip, err)
	}
}

func TestInspectPrerequisites(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, "session.json")
	if err := os.WriteFile(state, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	modes := []cepp.AuthMode{cepp.AuthNone, cepp.AuthNativeAmbient, cepp.AuthFile, cepp.AuthEnvVar, cepp.AuthIsolatedLogin}
	opts := auth.InspectOptions{
		Contract: cepp.AuthContract{SupportedModes: modes, DefaultMode: cepp.AuthNone,
			DefaultEnvVars: []string{"TOKEN"}, IsolatedLoginCommand: "example login --home {{auth_home}}"},
		AuthStateFile: "session.json", LookupEnv: func(name string) (string, bool) { return "value", name == "TOKEN" },
	}
	for _, mode := range modes {
		p := auth.InspectPrerequisites(cepp.AuthSelector{Mode: mode, AuthSource: state, AuthHome: home}, opts)
		if !p.IsolationCompatible || !p.LocalPrerequisitesMet {
			t.Errorf("%s: %+v", mode, p)
		}
	}
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	p := auth.InspectPrerequisites(cepp.AuthSelector{Mode: cepp.AuthIsolatedLogin, AuthHome: home}, opts)
	if !p.LoginRequired || p.LocalPrerequisitesMet || p.LoginHint != "example login --home '"+home+"'" {
		t.Fatalf("login hint: %+v", p)
	}
}

func TestIsolatedLoginHintQuotesLiteralPath(t *testing.T) {
	const home = "/tmp/home $(unexpected) ' `example`"
	for _, template := range []string{
		"printf '%s' <auth_home>",
		"printf '%s' \"{{auth_home}}\"",
		"printf '%s' '<auth_home>'",
	} {
		hint := auth.RenderIsolatedLoginCommand(template, home)
		out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", hint).CombinedOutput()
		if err != nil || string(out) != home {
			t.Fatalf("template %q: rendered %q, output %q, error %v", template, hint, out, err)
		}
	}
}

func TestEnvMetadataAndRedactionAgree(t *testing.T) {
	env := map[string]string{
		"MODEL": "public", "LANG": "C", "model_ToKen": "example",
		"Provider_API_Key": "example-long", "password": "example", "PRIVATE_FILE": "",
	}
	if !auth.SensitiveEnvName("model_ToKen") || auth.SensitiveEnvName("MODEL") {
		t.Fatal("sensitive name detection must be case-insensitive")
	}
	if names := auth.NonSensitiveEnvNames(env); !slices.Equal(names, []string{"LANG", "MODEL"}) {
		t.Fatalf("metadata names = %q", names)
	}
	redact := auth.NewRedactorFromEnv(env)
	if got := redact.String("public example-long / example"); got != "public [REDACTED] / [REDACTED]" {
		t.Fatalf("overlapping credentials: %q", got)
	}
}
