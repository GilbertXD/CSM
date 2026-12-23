package usage

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Snapshot is an observation of completed native messages in one dispatch.
// It is never a dispatch authorization, a provider bill, or a publication receipt.
type Snapshot struct {
	Sequence   int64     `json:"sequence,omitempty"`
	Step       string    `json:"step_id"`
	Executor   string    `json:"executor"`
	Offset     int64     `json:"offset"`
	Turns      int64     `json:"model_turns"`
	Input      int64     `json:"input_tokens"`
	Cached     int64     `json:"cached_input_tokens"`
	Write      *int64    `json:"cache_write_tokens,omitempty"`
	Output     int64     `json:"output_tokens"`
	Reasoning  *int64    `json:"reasoning_tokens,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Model      string    `json:"model,omitempty"`
	Incomplete bool      `json:"incomplete,omitempty"`
	Updated    time.Time `json:"updated_at"`
}

const (
	snapshotFile = "usage.live.json"
	maxMessage   = 8 << 20
	maxCounter   = 1 << 45
)

var identity = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./:-]{0,127}$`)

type collector struct {
	Snapshot
	seen   map[[32]byte]bool
	skip   bool
	onLine func([]byte, int64)
}

type nativeUsage struct {
	Input, Output, CacheRead, CacheWrite, Reasoning, TotalTokens *int64
	InputTokens                                                  *int64 `json:"input_tokens"`
	OutputTokens                                                 *int64 `json:"output_tokens"`
	Cached                                                       *int64 `json:"cached_input_tokens"`
	Creation                                                     *int64 `json:"cache_creation_input_tokens"`
	Read                                                         *int64 `json:"cache_read_input_tokens"`
	Write                                                        *int64 `json:"cache_write_input_tokens"`
	Reason                                                       *int64 `json:"reasoning_output_tokens"`
}

func validCount(v *int64) bool { return v != nil && *v >= 0 && *v <= maxCounter }
func sumOptional(old, v *int64, first bool) *int64 {
	if v == nil || old == nil && !first {
		return nil
	}
	n := *v
	if old != nil {
		n += *old
	}
	return &n
}

func (c *collector) consume(line []byte) {
	// Avoid decoding the stream of token deltas or any tool output.
	kind := map[string]string{"pi": "message_end", "codex": "turn.completed", "claude": "result"}[c.Executor]
	if !bytes.Contains(line[:min(len(line), 256)], []byte(`"`+kind+`"`)) {
		return
	}
	var e struct {
		Type    string
		Usage   nativeUsage
		Message struct {
			Role, Provider, Model, ResponseID string
			Usage                             nativeUsage
		}
	}
	if json.Unmarshal(line, &e) != nil {
		c.Incomplete = true
		return
	}
	if e.Type != kind {
		return
	}
	u := e.Usage
	in, out, cache, write, reason := u.InputTokens, u.OutputTokens, u.Cached, u.Write, u.Reason
	var provider, model string
	switch c.Executor {
	case "pi":
		if e.Message.Role != "assistant" {
			return
		}
		if id := e.Message.ResponseID; id != "" {
			key := sha256.Sum256([]byte(id))
			if c.seen[key] {
				return
			}
			c.seen[key] = true
		}
		u = e.Message.Usage
		in, out, cache, write, reason = u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Reasoning
		provider, model = e.Message.Provider, e.Message.Model
	case "claude":
		// Claude's result is a per-invocation total, never sum intermediate assistant events.
		if c.Turns != 0 {
			c.Incomplete = true
			return
		}
		cache, write = u.Read, u.Creation
	}
	if !validCount(in) || !validCount(out) || !validCount(cache) || (write != nil || c.Executor != "codex") && !validCount(write) || reason != nil && (!validCount(reason) || *reason > *out) {
		c.Incomplete = true
		return
	}
	input := *in
	if c.Executor != "codex" {
		input += *cache + *write
	}
	if *cache > input || write != nil && *write > input-*cache || u.TotalTokens != nil && *u.TotalTokens != input+*out || c.Input+input > maxCounter || c.Output+*out > maxCounter {
		c.Incomplete = true
		return
	}
	first := c.Turns == 0
	if first {
		if identity.MatchString(provider) {
			c.Provider = provider
		}
		if identity.MatchString(model) {
			c.Model = model
		}
	} else {
		if c.Provider != provider {
			c.Provider = ""
		}
		if c.Model != model {
			c.Model = ""
		}
	}
	c.Write = sumOptional(c.Write, write, first)
	c.Reasoning = sumOptional(c.Reasoning, reason, first)
	c.Input += input
	c.Cached += *cache
	c.Output += *out
	c.Turns++
}

func (s Snapshot) valid() bool {
	return s.Turns > 0 && s.Turns <= 1000000 && validCount(&s.Input) && validCount(&s.Cached) && validCount(&s.Output) && s.Cached <= s.Input && (s.Write == nil || validCount(s.Write) && *s.Write <= s.Input-s.Cached) && (s.Reasoning == nil || validCount(s.Reasoning) && *s.Reasoning <= s.Output) && (s.Model == "" || identity.MatchString(s.Model)) && (s.Provider == "" || identity.MatchString(s.Provider))
}

func regular(root *os.Root, name string) (*os.File, os.FileInfo) {
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() {
		return nil, nil
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		f.Close()
		return nil, nil
	}
	return f, actual
}

// Read complete lines only. A partial last event is read again on the next tick.
func (c *collector) scan(f *os.File, size int64) {
	if size <= c.Offset {
		return
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, c.Offset, size-c.Offset), 64<<10)
	pos := c.Offset
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return
		}
		pos += int64(len(chunk))
		if len(line)+len(chunk) > maxMessage {
			c.Incomplete = true
			c.skip = true
		}
		if !c.skip {
			line = append(line, chunk...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		c.Offset = pos
		if !c.skip {
			if c.onLine != nil {
				c.onLine(line, size)
			}
			c.consume(line)
		} else if c.onLine != nil {
			c.onLine(nil, size)
		}
		line = line[:0]
		c.skip = false
	}
}

func SupportsObservation(ex string) bool { return ex == "pi" || ex == "codex" || ex == "claude" }

// Observe is read-only. Older executions and a crash between two snapshots
// can be reconstructed from completed messages in the step-local JSONL.
func Observe(root *os.Root, step, ex string) (Snapshot, bool) {

	log, st := regular(root, "stdout.log")
	if log != nil {
		defer log.Close()
	}
	var s Snapshot
	if f, info := regular(root, snapshotFile); f != nil {
		defer f.Close()
		if info.Size() < 4096 && json.NewDecoder(f).Decode(&s) == nil && s.Step == step && s.Executor == ex && s.valid() && (s.Sequence > 0 || s.Offset > 0 && (log == nil || st.Size() == s.Offset)) {
			return s, true
		}
	}
	if log == nil || !SupportsObservation(ex) {
		return Snapshot{}, false
	}
	c := collector{Snapshot: Snapshot{Step: step, Executor: ex, Updated: st.ModTime().UTC()}, seen: make(map[[32]byte]bool)}
	c.scan(log, st.Size())
	return c.Snapshot, c.valid()
}

// Meter receives cumulative CEPP events without blocking the protocol reader.
// Native JSONL is the fallback for existing plugins, never an additional charge.
type Meter struct {
	step, executor string
	latest         atomic.Pointer[Snapshot]
	stop, done     chan struct{}
}

func (m *Meter) Accept(message string) {
	var p cepp.UsageProgress
	if len(message) > 1024 || cepp.DecodeObject([]byte(message), &p) != nil || !p.Valid() {
		return
	}
	next := Snapshot{Step: m.step, Executor: m.executor, Sequence: p.Sequence, Turns: p.ModelTurns, Input: p.Input, Cached: p.Cached, Output: p.Output, Write: p.Write, Reasoning: p.Reasoning, Updated: time.Now().UTC()}
	// Each plugin has a single protocol reader. Duplicates, stale events and
	// counter resets must not replace the last consistent observation.
	if old := m.latest.Load(); old != nil && (old.Sequence >= next.Sequence || old.Turns > next.Turns || old.Input > next.Input || old.Cached > next.Cached || old.Output > next.Output || regressed(old.Write, next.Write) || regressed(old.Reasoning, next.Reasoning)) {
		return
	}
	m.latest.Store(&next)
}
func regressed(a, b *int64) bool { return a != nil && (b == nil || *a > *b) }

func (m *Meter) Close() { close(m.stop); <-m.done }

func persist(root *os.Root, s *Snapshot) bool {
	name := fmt.Sprintf(".usage-%d.tmp", time.Now().UnixNano())
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	defer root.Remove(name)
	err = json.NewEncoder(f).Encode(s)
	return f.Close() == nil && err == nil && root.Rename(name, snapshotFile) == nil
}

// Follow tails a private dispatch artifact. Failure to observe must never
// turn a successful execution into a retry. The caller owns root.
func Follow(root *os.Root, step, ex string) *Meter {
	return FollowObserved(root, step, ex, nil)
}

// FollowObserved shares the live JSONL reader with an execution observer.
// The observer sees one complete, borrowed line at a time, or nil for a gap.
// Its second argument is the end offset shared by all lines in this poll.
// It is never run during status reads or reconstruction of historical usage.
func FollowObserved(root *os.Root, step, ex string, onLine func([]byte, int64)) *Meter {
	m := &Meter{step: step, executor: ex, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(m.done)
		tick := time.NewTicker(350 * time.Millisecond)
		defer tick.Stop()
		c := collector{Snapshot: Snapshot{Step: step, Executor: ex}, seen: make(map[[32]byte]bool), onLine: onLine}
		var lastOffset, lastSeq int64
		poll := func() {
			if s := m.latest.Load(); s != nil {
				if s.Sequence > lastSeq && persist(root, s) {
					lastSeq = s.Sequence
				}
				if onLine == nil {
					return
				}
			}
			if !SupportsObservation(ex) {
				return
			}
			log, info := regular(root, "stdout.log")
			if log == nil {
				return
			}
			defer log.Close()
			before := c.Turns
			c.scan(log, info.Size())
			if c.Turns != before {
				c.Updated = time.Now().UTC()
			}
			if m.latest.Load() == nil && c.valid() && lastOffset != c.Offset && persist(root, &c.Snapshot) {
				lastOffset = c.Offset
			}
		}
		for {
			select {
			case <-tick.C:
				poll()
			case <-m.stop:
				poll()
				return
			}
		}
	}()
	return m
}

// Reconcile replaces missing counters only. A structured receipt wins even
// when the replayable stream is shorter, duplicated or otherwise inconsistent.
func (s Snapshot) Reconcile(rec *RawRecord) {
	if rec.Scope != "per_call" {
		return
	}
	total := s.Input + s.Output
	if rec.Known {
		if s.Incomplete || rec.TotalTokens == nil || *rec.TotalTokens != total || rec.InputTokens == nil || *rec.InputTokens != s.Input || rec.OutputTokens == nil || *rec.OutputTokens != s.Output || rec.CachedInputTokens != nil && *rec.CachedInputTokens != s.Cached {
			rec.Observation = "receipt_mismatch"
			return
		}
		rec.Observation = "matched_receipt"
	} else {
		rec.Source = "session_log"
		if s.Sequence > 0 {
			rec.Source = "native_event"
		}
		rec.Known = true
		rec.Partial = true
		rec.Observation = "completed_messages_only"
		rec.UnknownReason = ""
		rec.InputTokens, rec.OutputTokens, rec.TotalTokens = &s.Input, &s.Output, &total
		rec.ObservedAt = s.Updated
	}
	yes := true
	if rec.InputIncludesCached == nil {
		rec.InputIncludesCached = &yes
	}
	if rec.OutputIncludesReasoning == nil {
		rec.OutputIncludesReasoning = &yes
	}
	if rec.CachedInputTokens == nil {
		rec.CachedInputTokens = &s.Cached
	}
	if rec.CacheWriteTokens == nil && s.Write != nil {
		rec.CacheWriteTokens = s.Write
		rec.InputIncludesCacheWrite = &yes
	}
	if rec.ReasoningTokens == nil {
		rec.ReasoningTokens = s.Reasoning
	}
	if rec.ProviderRequests == nil && (s.Sequence > 0 || s.Executor == "pi") {
		rec.ProviderRequests = &s.Turns
		rec.ProviderRequestScope = "model_turns"
	}
	if rec.Model == "" {
		rec.Model = s.Model
	}
	if rec.Provider == "" {
		rec.Provider = s.Provider
	}
}
