package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

type exportedFile struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	SHA   string `json:"sha256"`
}

type fileDelivery struct {
	Run    string         `json:"run_id"`
	Graph  int            `json:"graph_id"`
	Task   string         `json:"task_id"`
	Result string         `json:"result_sha256"`
	To     string         `json:"to"`
	Files  []exportedFile `json:"files"`
}

func validDeliverable(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, "\\\r\n\x00")
}

func copyDeliverable(root *os.File, name, staging string) (exportedFile, error) {
	item := exportedFile{Path: name}
	src, err := openDeliverable(root, name)
	if err != nil {
		return item, err
	}
	defer src.Close()
	h := sha256.New()
	var dst io.Writer = h
	var f *os.File
	if staging != "" {
		path := filepath.Join(staging, name)
		if err = hostfs.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return item, err
		}
		f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return item, err
		}
		dst = io.MultiWriter(f, h)
	}
	item.Bytes, err = io.Copy(dst, src)
	if f != nil {
		if err == nil {
			err = f.Sync()
		}
		err = errors.Join(err, f.Close())
	}
	item.SHA = fmt.Sprintf("%x", h.Sum(nil))
	return item, err
}

func (r *planRun) exportFiles(ctx context.Context, f *flag.FlagSet, out, stderr io.Writer) int {
	fail := func(err error) int { return commandError(out, stderr, "file_delivery", err.Error()) }
	task, to := flagValue[string](f, "task-id"), flagValue[string](f, "to")
	names := flagValue[[]string](f, "file")
	apply, digest := flagValue[bool](f, "apply"), flagValue[string](f, "preview-digest")
	if task == "" || to == "" || !utf8.ValidString(to) || len(names) == 0 || apply != (digest != "") {
		return fail(errors.New("specify --task-id, --file and --to. Use --apply and --preview-digest together"))
	}
	graph := r.Record.Revision
	if flagWasSet(f, "graph") {
		graph = flagValue[int](f, "graph")
	}
	workspace, res, err := r.ExportWorkspace(ctx, graph, task)
	if err != nil {
		return fail(err)
	}
	dir, err := os.Open(workspace)
	if err != nil {
		return fail(err)
	}
	defer dir.Close()
	dest, err := filepath.Abs(to)
	if err != nil {
		return fail(err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return fail(err)
	}
	dest = filepath.Join(parent, filepath.Base(dest))
	// Comparing directory identities also covers case-insensitive paths.
	state, err := os.Stat(filepath.Dir(r.Dir))
	if err != nil {
		return fail(err)
	}
	for path := parent; ; path = filepath.Dir(path) {
		st, err := os.Stat(path)
		if err != nil || !st.IsDir() {
			return fail(errors.New("destination parent must be an accessible directory"))
		}
		if os.SameFile(state, st) {
			return fail(errors.New("choose a destination outside the Run store"))
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	if _, e := os.Lstat(dest); !errors.Is(e, os.ErrNotExist) {
		return fail(errors.New("destination must be a new directory"))
	}
	target, err := os.Open(parent)
	if err != nil {
		return fail(err)
	}
	defer target.Close()
	staging := ""
	if apply {
		staging, err = hostfs.MkdirTemp(parent, ".csm-export-")
		if err != nil {
			return fail(err)
		}
		defer func() {
			if staging != "" {
				os.RemoveAll(staging)
			}
		}()
	}
	plan := fileDelivery{Run: r.Record.ID, Graph: graph, Task: task, Result: res.Body.SHA, To: dest}
	slices.Sort(names)
	for i, n := range names {
		if err = ctx.Err(); err != nil {
			return fail(err)
		}
		if i > 0 && names[i-1] == n {
			return fail(errors.New("duplicate --file"))
		}
		item, e := copyDeliverable(dir, n, staging)
		if e != nil {
			return fail(fmt.Errorf("cannot deliver %q: %w", n, e))
		}
		plan.Files = append(plan.Files, item)
	}
	key := fingerprint(plan)
	if apply {
		if key != digest {
			return fail(errors.New("files, result or destination changed. Preview again"))
		}
		if err = ctx.Err(); err != nil {
			return fail(err)
		}
		if err = publishDirectory(int(target.Fd()), filepath.Base(staging), filepath.Base(dest)); err != nil {
			return fail(err)
		}
		staging = ""
	}
	return reportJSON(out, stderr, struct {
		fileDelivery
		Preview string `json:"preview_digest"`
		Applied bool   `json:"applied"`
	}{plan, key, apply})
}
