//go:build unix

package isolation_test

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestOpenNoFollowRegularRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := isolation.OpenNoFollowRegular(path); err == nil {
		f.Close()
		t.Fatal("opened FIFO")
	}
	if err := isolation.CopyPrivateFile(path, path+".copy"); err == nil {
		t.Fatal("copied FIFO")
	}
}

func TestSnapshotPathsTieredSpecialEntries(t *testing.T) {
	for _, name := range []string{"socket", "fifo"} {
		t.Run(name, func(t *testing.T) {
			base := shortSnapshotTempDir(t)
			dir := filepath.Join(base, "tree")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, name)
			var listeners []*net.UnixListener
			create := func() {
				if name == "socket" {
					listeners = append(listeners, listenSnapshotSocket(t, path))
				} else if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			paths := []string{dir}
			opts := isolation.TieredSnapshotOptions{MaxEntries: 2}
			capture := func(special int) isolation.Snapshot {
				t.Helper()
				snapshot, stats, err := isolation.SnapshotPathsTiered(paths, nil, opts)
				if want := (isolation.TieredSnapshotStats{TotalEntries: 1 + special, SpecialMetadataEntries: special}); err != nil || stats != want {
					t.Fatalf("special snapshot coverage = %+v, %v, want %+v", stats, err, want)
				}
				return snapshot
			}
			checkDiff := func(before, after isolation.Snapshot, want ...string) {
				t.Helper()
				diff := isolation.DiffSnapshots(before, after)
				if !slices.Equal(diff.Unexpected, want) || len(diff.Exempt) != 0 {
					t.Fatalf("snapshot diff = %+v, want %v", diff, want)
				}
			}

			empty := capture(0)
			create()
			before := capture(1)
			checkDiff(empty, before, path)
			checkDiff(before, capture(1))
			for _, required := range []string{dir, path} {
				requiredOpts := opts
				requiredOpts.AlwaysHashPaths = []string{required}
				_, _, err := isolation.SnapshotPathsTiered(paths, nil, requiredOpts)
				if err == nil || !strings.Contains(err.Error(), "unsupported file type in required content-hashed path") {
					t.Fatalf("required content path %q accepted a special entry: %v", required, err)
				}
			}
			if _, err := isolation.SnapshotPaths(paths, nil, 2); err == nil || !strings.Contains(err.Error(), "unsupported file type in snapshot") {
				t.Fatalf("non-tiered snapshot accepted a special entry: %v", err)
			}

			original, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, original.Mode().Perm()^0o100); err != nil {
				t.Fatal(err)
			}
			changedMode := capture(1)
			checkDiff(before, changedMode, path)
			if err := os.Chmod(path, original.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			beforeReplacement := capture(1)
			if name == "socket" {
				// Keep the original listener active after unlinking the path.
				err = os.Remove(path)
			} else {
				// Keep the original inode allocated so it cannot be reused.
				err = os.Rename(path, filepath.Join(base, "original-fifo"))
			}
			if err != nil {
				t.Fatal(err)
			}
			checkDiff(beforeReplacement, capture(0), path)
			create()
			replacement, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(original, replacement) || original.Mode() != replacement.Mode() {
				t.Fatalf("replacement must have a different inode and the same mode")
			}
			replaced := capture(1)
			checkDiff(beforeReplacement, replaced, path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if name == "socket" {
				write(t, path, "regular file")
			} else {
				symlink(t, "missing-target", path)
			}
			after, stats, err := isolation.SnapshotPathsTiered(paths, nil, opts)
			if err != nil || stats.TotalEntries != 2 || stats.SpecialMetadataEntries != 0 {
				t.Fatalf("replacement snapshot coverage = %+v, %v", stats, err)
			}
			checkDiff(replaced, after, path)
			for _, listener := range listeners {
				if err := listener.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
					t.Fatal(err)
				}
				conn, err := listener.AcceptUnix()
				if err == nil {
					conn.Close()
					t.Fatal("snapshot connected to the socket")
				}
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("checking for a socket connection: %v", err)
				}
			}
		})
	}
}

func TestSnapshotPathsTieredUnreadableEntries(t *testing.T) {
	if os.Geteuid() == 0 {
		runPermissionTestAsNonRoot(t)
		return
	}
	for _, kind := range []string{"file", "directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, kind)
			if kind == "directory" {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, path, "oversized for content hashing")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(path, 0o700); err != nil {
					t.Error(err)
				}
			})
			_, _, err := isolation.SnapshotPathsTiered([]string{dir}, nil, isolation.TieredSnapshotOptions{MaxEntries: 2})
			if !errors.Is(err, os.ErrPermission) || errors.Is(err, isolation.ErrSnapshotLimitExceeded) ||
				errors.Is(err, isolation.ErrSnapshotConcurrentMutation) {
				t.Fatalf("unreadable entry error = %v", err)
			}
		})
	}
}

// Root can read mode-0000 entries. Run the same assertions with ordinary
// filesystem permissions in a child process when the test runner is root.
func runPermissionTestAsNonRoot(t *testing.T) {
	t.Helper()
	const unprivilegedID = 65534
	base, err := os.MkdirTemp("/tmp", "csm-permission-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			t.Error(err)
		}
	})
	// The test binary and its parent Go build directories may be private to root.
	if err := os.Chmod(base, 0o711); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(base, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(scratch, unprivilegedID, unprivilegedID); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(base, "permission.test")
	if err := os.WriteFile(child, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), child, "-test.v", "-test.run="+t.Name())
	cmd.Dir, cmd.Env = scratch, []string{"HOME=" + scratch, "TMPDIR=" + scratch}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: unprivilegedID, Gid: unprivilegedID}}
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "=== RUN   "+t.Name()+"\n") {
		t.Fatalf("run permission test as uid %d: %v\n%s", unprivilegedID, err, output)
	}
}

func TestSnapshotPathsTieredLargeMixedTree(t *testing.T) {
	t.Run("fifo", func(t *testing.T) {
		checkSnapshotPathsTieredLargeMixedTree(t, false)
	})
	t.Run("socket", func(t *testing.T) {
		checkSnapshotPathsTieredLargeMixedTree(t, true)
	})
}

func checkSnapshotPathsTieredLargeMixedTree(t *testing.T, withSocket bool) {
	t.Helper()
	dir := shortSnapshotTempDir(t)
	const smallFiles = 1100
	for i := range smallFiles {
		write(t, filepath.Join(dir, fmt.Sprintf("small-%04d", i)), "data")
	}
	sparse := filepath.Join(dir, "sparse")
	for _, path := range []string{sparse, filepath.Join(dir, "large")} {
		write(t, path, "initial bytes")
		if err := os.Truncate(path, 72<<20); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link")
	symlink(t, "sparse", link)
	symlink(t, "missing-target", filepath.Join(dir, "dangling"))
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	want := isolation.TieredSnapshotStats{TotalEntries: smallFiles + 6, ContentHashedFiles: smallFiles, MetadataOnlyFiles: 2, SpecialMetadataEntries: 1}
	if withSocket {
		listenSnapshotSocket(t, filepath.Join(dir, "socket"))
		want.TotalEntries++
		want.SpecialMetadataEntries++
	}
	opts := isolation.TieredSnapshotOptions{MaxEntries: want.TotalEntries, MaxFileContentBytes: 256 << 10, MaxContentBytes: 64 << 20}
	before, stats, err := isolation.SnapshotPathsTiered([]string{dir}, nil, opts)
	if err != nil || stats != want {
		t.Fatalf("mixed tree coverage = %+v, %v, want %+v", stats, err, want)
	}
	small := filepath.Join(dir, "small-0000")
	write(t, small, "edit")
	if err := os.Chmod(sparse, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(link), os.Remove(fifo)); err != nil {
		t.Fatal(err)
	}
	symlink(t, "large", link)
	want.TotalEntries--
	want.SpecialMetadataEntries--
	after, stats, err := isolation.SnapshotPathsTiered([]string{dir}, nil, opts)
	if err != nil || stats != want {
		t.Fatalf("updated mixed tree coverage = %+v, %v, want %+v", stats, err, want)
	}
	if diff := isolation.DiffSnapshots(before, after); !slices.Equal(diff.Unexpected, []string{fifo, link, small, sparse}) || len(diff.Exempt) != 0 {
		t.Fatalf("mixed tree diff = %+v", diff)
	}
}

func shortSnapshotTempDir(t *testing.T) string {
	t.Helper()
	// Unix-domain addresses have a short path limit on some hosts.
	dir, err := os.MkdirTemp("/tmp", "csm-snapshot-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func listenSnapshotSocket(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	socket := listener.(*net.UnixListener)
	socket.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		if err := socket.Close(); err != nil {
			t.Error(err)
		}
	})
	return socket
}
