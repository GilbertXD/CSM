package verifier

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

const maxInput = 32 << 20

func readInput(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxInput {
		return nil, fmt.Errorf("expected regular verification input up to %d bytes: %s", maxInput, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(st, info) {
		return nil, fmt.Errorf("verification input changed while opening %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxInput+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxInput {
		return nil, fmt.Errorf("oversized verification input %s", path)
	}
	return data, nil
}

func externalFile(c *CommandSpec, j int, path string) bool {
	return filepath.IsAbs(path) && (slices.Contains(c.InputArgs, j) || slices.Contains([]string{".py", ".js", ".mjs", ".cjs", ".ts", ".rb", ".pl", ".sh", ".bash", ".php", ".lua", ".ps1"}, strings.ToLower(filepath.Ext(path))))
}

// PinInputs binds trusted external scripts and explicitly selected file arguments.
// A stable content path keeps unchanged checks reusable across plan revisions.
func PinInputs(root string, commands []CommandSpec) error {
	for i := range commands {
		c := &commands[i]
		if len(c.Pinned) > 0 {
			return fmt.Errorf("pinned_inputs is reserved for Core")
		}
		for _, index := range c.InputArgs {
			if index < 0 || index >= len(c.Argv) || !filepath.IsAbs(c.Argv[index]) {
				return fmt.Errorf("%s: input_args requires absolute file arguments", c.ID)
			}
		}
		for j, path := range c.Argv {
			if !externalFile(c, j, path) {
				continue
			}
			data, err := readInput(path)
			if err != nil {
				return err
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(data))
			dir := filepath.Join(root, "acceptance", digest)
			if err := hostfs.MkdirAll(dir, 0700); err != nil {
				return err
			}
			dest := filepath.Join(dir, filepath.Base(path))
			mode := os.FileMode(0400)
			if j == 0 {
				st, err := os.Stat(path)
				if err != nil || !hostfs.Executable(st) {
					return fmt.Errorf("script is not executable: %s", path)
				}
				mode = 0500
				// A script previously passed as data may now be executable.
				dest = filepath.Join(dir, "exec", filepath.Base(path))
				if err := hostfs.MkdirAll(filepath.Dir(dest), 0700); err != nil {
					return err
				}
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err == nil {
				_, err = f.Write(data)
				closeErr := f.Close()
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
			} else if !os.IsExist(err) {
				return err
			}
			c.Argv[j] = dest
			if c.Pinned == nil {
				c.Pinned = map[string]string{}
			}
			c.Pinned[dest] = digest
		}
	}
	return CheckInputs(commands)
}

func CheckInputs(commands []CommandSpec) error {
	for _, c := range commands {
		for j, path := range c.Argv {
			if externalFile(&c, j, path) && c.Pinned[path] == "" {
				return fmt.Errorf("unbound external verification input in %s, submit a new verification spec", c.ID)
			}
		}
		for path, digest := range c.Pinned {
			data, err := readInput(path)
			if err != nil || !slices.Contains(c.Argv, path) || fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
				return fmt.Errorf("verification input missing or changed: %s (%s)", c.ID, path)
			}
		}
	}
	return nil
}
