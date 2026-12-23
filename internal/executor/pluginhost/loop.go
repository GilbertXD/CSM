package pluginhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

var (
	errToolLoop             = errors.New("same failed tool sequence repeated three times without workspace changes")
	errNativeQuotaExhausted = errors.New("provider quota exhausted")
)

type nativeMonitor struct {
	*usage.Meter
	cancel context.CancelCauseFunc
}

func (m nativeMonitor) Close() {
	m.Meter.Close() // synchronous final poll, including a fast provider rejection
	m.cancel(nil)
}

// A single, step-local JSONL reader feeds the usage meter and both stop
// conditions. No prompts, command arguments or outputs are copied to state.
func watchNative(ctx context.Context, root *os.Root, workspace, step, ex string) (context.Context, nativeMonitor) {
	ctx, cancel := context.WithCancelCause(ctx)
	guard := toolGuard{workspace: workspace}
	meter := usage.FollowObserved(root, step, ex, func(line []byte, batch int64) {
		if ctx.Err() != nil {
			return
		}
		switch {
		case nativeQuotaExhausted(ex, line):
			cancel(errNativeQuotaExhausted)
		case guard.consume(ex, line, batch):
			cancel(errToolLoop)
		}
	})
	return ctx, nativeMonitor{meter, cancel}
}

const maxSequence = 8

type toolStep struct {
	tool           string
	action, result [sha256.Size]byte
	failed         bool
}

type toolGuard struct {
	workspace        string
	tool             string
	pending, command [sha256.Size]byte
	history          []toolStep
	seen             [][sha256.Size]byte
	before           map[string]os.FileInfo
	batch            int64
	inBatch          int
}

// An edit, unknown action or ambiguous correlation breaks the sequence.
// Keep recent IDs so replayed completions cannot become additional attempts.
func (g *toolGuard) reset() {
	g.pending = [sha256.Size]byte{}
	g.before = nil
	g.history = g.history[:0]
	g.inBatch = 0
}

func (g *toolGuard) start(id, name string, args []byte) {
	if id == "" || g.pending != [sha256.Size]byte{} || len(args) == 0 ||
		(name != "bash" && name != "Bash" && name != "read" && name != "Read" && name != "Glob" && name != "Grep") {
		g.reset()
		return
	}
	g.tool = name
	g.pending = sha256.Sum256([]byte(id))
	g.command = sha256.Sum256(args)
}

// Pi and Claude return JSON argument objects. Reject missing inputs and
// compare equivalent objects even when their field order differs.
func (g *toolGuard) startJSON(id, name string, raw json.RawMessage) {
	args := jsontext.Value(raw)
	if args.Format(jsontext.ReorderRawObjects(true)) != nil || len(args) <= 2 || args[0] != '{' {
		g.reset()
		return
	}
	if name == "bash" || name == "Bash" {
		var input struct{ Command string }
		if json.Unmarshal(args, &input) != nil || strings.TrimSpace(input.Command) == "" {
			g.reset()
			return
		}
	}
	g.start(id, name, args)
}

func (g *toolGuard) completeJSON(id string, result json.RawMessage, failed bool) bool {
	if failed {
		// Only explicit diagnostic text provides a matchable failure.
		var text string
		if json.Unmarshal(result, &text) != nil {
			var parts []struct{ Type, Text string }
			if json.Unmarshal(result, &parts) == nil {
				for _, p := range parts {
					if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
						text = p.Text
						break
					}
				}
			}
		}
		if strings.TrimSpace(text) == "" {
			g.reset()
			return false
		}
	}
	return g.complete(id, result, failed)
}

func (g *toolGuard) complete(id string, result []byte, failed bool) bool {
	key := sha256.Sum256([]byte(id))
	// Failed reads or searches alone are not evidence of a stuck build.
	if id == "" || key != g.pending || slices.Contains(g.seen, key) ||
		(failed && (g.tool != "bash" && g.tool != "Bash" || len(bytes.TrimSpace(result)) == 0)) {
		g.reset()
		return false
	}
	g.pending = [sha256.Size]byte{}
	g.seen = append(g.seen, key)
	if len(g.seen) > 3*maxSequence {
		g.seen = g.seen[1:]
	}
	g.history = append(g.history, toolStep{g.tool, g.command, sha256.Sum256(result), failed})
	if len(g.history) > 3*maxSequence {
		g.history = g.history[1:]
	}
	g.inBatch++
	if !failed || (g.before != nil && !repeatedSequence(g.history, g.inBatch)) {
		return false
	}
	// Snapshot only at the first failure and when a loop is suspected.
	// Inspect metadata, never follow symlinks or run Git in a live workspace.
	// If coverage is incomplete, rely on the separate execution deadline.
	after := captureLoopWorkspace(g.workspace)
	if after == nil {
		g.reset()
		g.workspace = "" // avoid repeating an expensive, incomplete walk
		return false
	}
	if g.before != nil {
		if maps.EqualFunc(g.before, after, isolation.SameSnapshotFile) {
			return true
		}
		g.reset()
	}
	g.before = after
	return false
}

// Read only metadata. SameSnapshotFile compares device/inode, mode, link
// count, size, mtime and ctime. Bound both directory batches and total work,
// including on repositories that accidentally include large build trees.
func captureLoopWorkspace(workspace string) map[string]os.FileInfo {
	deadline := time.Now().Add(120 * time.Millisecond)
	if !filepath.IsAbs(workspace) || filepath.Dir(workspace) == workspace || workspace == os.Getenv("HOME") {
		return nil
	}
	info, err := os.Lstat(workspace)
	if err != nil || !info.IsDir() {
		return nil
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil
	}
	defer root.Close()
	files := map[string]os.FileInfo{".": info}
	queue := []string{"."}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		dir, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		if err != nil {
			return nil
		}
		for {
			items, readErr := dir.ReadDir(64)
			if len(files)+len(items) > 16384 || time.Now().After(deadline) {
				dir.Close()
				return nil
			}
			for _, item := range items {
				path := filepath.Join(name, item.Name())
				stat, err := root.Lstat(path)
				if err != nil {
					dir.Close()
					return nil
				}
				files[path] = stat
				if stat.IsDir() {
					queue = append(queue, path)
				}
			}
			if readErr != nil {
				end, err := dir.Stat()
				dir.Close()
				if readErr != io.EOF || err != nil || !isolation.SameSnapshotFile(files[name], end) {
					return nil
				}
				break
			}
		}
	}
	return files
}

func repeatedSequence(history []toolStep, inBatch int) bool {
	// A single poll only sees the workspace after all of its commands.
	// Require at least two separate observations of the failed operation.
	n := len(history)
	for k := 1; k <= maxSequence && 3*k <= n; k++ {
		if inBatch <= 2*k && slices.Equal(history[n-3*k:n-k], history[n-2*k:]) {
			return true
		}
	}
	return false
}

func (g *toolGuard) consume(ex string, line []byte, batch int64) bool {
	if batch != g.batch {
		g.batch = batch
		g.inBatch = 0
	}
	if g.workspace == "" {
		return false
	}
	if line == nil {
		g.reset()
		return false
	}
	head := line[:min(256, len(line))]
	switch ex {
	case "pi":
		if !bytes.Contains(head, []byte(`"tool_execution_start"`)) && !bytes.Contains(head, []byte(`"tool_execution_end"`)) {
			return false
		}
		var e struct {
			Type, ToolName, ToolCallID string
			Args                       json.RawMessage
			IsError                    *bool
			Result                     struct{ Content json.RawMessage }
		}
		if json.Unmarshal(line, &e) != nil {
			g.reset()
		} else if e.Type == "tool_execution_start" {
			g.startJSON(e.ToolCallID, e.ToolName, e.Args)
		} else if e.Type == "tool_execution_end" {
			if e.IsError == nil || e.ToolName != g.tool || len(e.Result.Content) == 0 {
				g.reset()
				return false
			}
			return g.completeJSON(e.ToolCallID, e.Result.Content, *e.IsError)
		}
	case "codex":
		if !bytes.Contains(head, []byte(`"item.completed"`)) {
			return false
		}
		var e struct {
			Type string
			Item struct {
				Type, ID, Command, Status string
				Exit                      *int   `json:"exit_code"`
				Output                    string `json:"aggregated_output"`
			}
		}
		if json.Unmarshal(line, &e) != nil {
			g.reset()
			return false
		}
		i := e.Item
		if e.Type != "item.completed" || i.Type == "agent_message" {
			return false
		}
		if i.Type != "command_execution" || strings.TrimSpace(i.Command) == "" || i.Exit == nil || (*i.Exit != 0 && i.Status != "failed") || (*i.Exit == 0 && i.Status != "completed") {
			g.reset()
			return false
		}
		g.start(i.ID, "bash", []byte(i.Command))
		return g.complete(i.ID, []byte(i.Output), *i.Exit != 0)
	case "claude":
		if !bytes.Contains(line, []byte(`"tool_use"`)) && !bytes.Contains(line, []byte(`"tool_result"`)) {
			return false
		}
		var e struct {
			Type    string
			Message struct {
				Content []struct {
					Type, ID, Name string
					ToolUseID      string `json:"tool_use_id"`
					Input, Content json.RawMessage
					IsError        bool `json:"is_error"`
				}
			}
		}
		if json.Unmarshal(line, &e) != nil {
			g.reset()
			return false
		}
		for _, part := range e.Message.Content {
			if e.Type == "assistant" && part.Type == "tool_use" {
				g.startJSON(part.ID, part.Name, part.Input)
			} else if e.Type == "user" && part.Type == "tool_result" {
				return g.completeJSON(part.ToolUseID, part.Content, part.IsError)
			}
		}
	}
	return false
}
