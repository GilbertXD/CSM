package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func liveFixture(t *testing.T) (*os.Root, *os.File) {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	f, err := root.OpenFile("stdout.log", os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return root, f
}

const piEvent = `{"type":"message_end","message":{"role":"assistant","responseId":"r1","provider":"demo","model":"small","content":"private","usage":{"input":5,"cacheRead":20,"cacheWrite":2,"output":7,"reasoning":4,"totalTokens":34}}}`

func TestLiveSnapshotReconcile(t *testing.T) {
	root, f := liveFixture(t)
	stop := Follow(root, "s", "pi")
	fmt.Fprintln(f, piEvent)
	fmt.Fprintln(f, piEvent)
	fmt.Fprintln(f, strings.Replace(piEvent, "assistant", "user", 1))
	fmt.Fprintln(f, `{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"private"}}`)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := root.Stat(snapshotFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, err := root.ReadFile(snapshotFile)
	stop.Close()
	if err != nil || strings.Contains(string(b), "private") {
		t.Fatal(err, string(b))
	}
	fmt.Fprint(f, strings.Replace(piEvent, "r1", "r2", 1))
	s, ok := Observe(root, "s", "pi")
	if !ok || s.Turns != 1 || s.Input != 27 || s.Cached != 20 || *s.Write != 2 || *s.Reasoning != 4 {
		t.Fatal(s)
	}
	// Complete the last line after a crash. A persisted snapshot never doubles the tail.
	fmt.Fprintln(f)
	s, ok = Observe(root, "s", "pi")
	if !ok || s.Turns != 2 {
		t.Fatal(s)
	}
	raw := RawRecord{DispatchID: "a", Scope: "per_call"}
	s.Reconcile(&raw)
	summary := Normalize([]RawRecord{raw})
	a := summary.RunTotal
	if a.Total.KnownSubtotal != 68 || a.UncachedInput.KnownSubtotal != 10 || a.Total.TotalKnown != nil || a.Completeness != "partial" || a.ModelTurns.KnownSubtotal != 2 || a.ProviderRequests.KnownCount != 0 {
		t.Fatal(a)
	}
	raw.Partial = false
	raw.TotalTokens = intPtr(70)
	s.Reconcile(&raw)
	if *raw.TotalTokens != 70 || raw.Observation != "receipt_mismatch" {
		t.Fatal(raw)
	}
}

func TestNativeUsageFormats(t *testing.T) {
	for _, tc := range []struct {
		ex, line string
		total    int64
	}{
		{"codex", `{"type":"turn.completed","usage":{"input_tokens":20,"cached_input_tokens":12,"output_tokens":8,"reasoning_output_tokens":6}}`, 28},
		{"claude", `{"type":"result","usage":{"input_tokens":5,"cache_read_input_tokens":12,"cache_creation_input_tokens":3,"output_tokens":8}}`, 28},
		{"pi", strings.Replace(piEvent, `"cacheRead":20`, `"cacheRead":-1`, 1), 0},
		{"pi", strings.Replace(piEvent, `"reasoning":4`, `"reasoning":40`, 1), 0},
		{"pi", strings.Replace(piEvent, `"totalTokens":34`, `"totalTokens":35`, 1), 0},
		{"unknown", piEvent, 0},
	} {
		root, f := liveFixture(t)
		fmt.Fprintln(f, tc.line)
		s, ok := Observe(root, "s", tc.ex)
		if ok != (tc.total > 0) || s.Input+s.Output != tc.total {
			t.Fatal(tc.ex, s)
		}
	}
}

func TestMeterRejectsLinks(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "private"), []byte(piEvent+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private", filepath.Join(d, "stdout.log")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, ok := Observe(root, "s", "pi"); ok {
		t.Fatal("followed a link")
	}
}

func TestCumulativeUsageEvents(t *testing.T) {
	root, _ := liveFixture(t)
	m := Follow(root, "step", "custom")
	m.Accept(`{"sequence":1,"model_turns":1,"input_tokens":20,"cached_input_tokens":8,"output_tokens":6}`)
	m.Accept(`{"sequence":2,"model_turns":2,"input_tokens":50,"cached_input_tokens":17,"output_tokens":9}`)
	for _, bad := range []string{
		`{"sequence":2,"model_turns":3,"input_tokens":55,"cached_input_tokens":17,"output_tokens":10}`,
		`{"sequence":3,"model_turns":3,"input_tokens":20,"cached_input_tokens":15,"output_tokens":7}`,
		`{"sequence":4,"model_turns":3,"input_tokens":55,"cached_input_tokens":30,"output_tokens":16,"prompt":"ignored"}`,
		`{"sequence":5,"model_turns":3,"input_tokens":55,"cached_input_tokens":60,"output_tokens":16}`,
	} {
		m.Accept(bad)
	}
	m.Close()
	s, ok := Observe(root, "step", "custom")
	if !ok || s.Turns != 2 || s.Sequence != 2 || s.Input+s.Output != 59 {
		t.Fatal(s)
	}
	raw := RawRecord{Scope: "per_call"}
	s.Reconcile(&raw)
	if !raw.Partial || raw.Source != "native_event" || *raw.ProviderRequests != 2 {
		t.Fatal(raw)
	}
}
