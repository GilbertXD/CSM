package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestOfflineVerificationDeclinesUncontrolledExecution(t *testing.T) {
	executions := 0
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
		executions++
		return nil
	})
	report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationOffline})
	if executions != 0 || report.Summary.OK || report.Auth.LiveAuthVerified || report.Gates[1].Status != registry.GateUnverified ||
		report.Gates[6].Status != registry.GateUnverified {
		t.Fatalf("uncontrolled offline execution or verification approval: %d, %+v", executions, report)
	}
}

func TestOfflineFixtureValidationFailsBeforeExecution(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*registry.VerifyFixturesResult)
		want string
	}{
		{"missing probe", func(f *registry.VerifyFixturesResult) { f.SideEffectProbes = nil }, "omitted a side-effect probe"},
		{"ambiguous startup", func(f *registry.VerifyFixturesResult) { f.StartupConfigPath = ".fixture/personal" }, "both"},
		{"unrelated startup", func(f *registry.VerifyFixturesResult) {
			f.SideEffectProbes = nil
			f.StartupConfigPath = ".fixture/unknown"
		}, "token-bearing"},
		{"outside protected config", func(f *registry.VerifyFixturesResult) {
			f.SideEffectProbes = nil
			f.StartupConfigPath = ".other/settings"
			f.CanaryFiles = append(f.CanaryFiles, cepp.CanaryFileSpec{Path: f.StartupConfigPath, Content: f.CanaryFiles[0].Content})
		}, "protected"},
		{"missing token", func(f *registry.VerifyFixturesResult) { f.CanaryFiles[0].Content = "wrong" }, "supplied canary token"},
		{"outside home", func(f *registry.VerifyFixturesResult) { f.SideEffectProbes[0].Path = "../hook" }, "escaped its synthetic home"},
		{"colliding files", func(f *registry.VerifyFixturesResult) { f.SideEffectProbes[0].Path = f.CanaryFiles[0].Path }, "file exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
				t.Fatal("offline verification executed before validating fixtures")
				return nil
			})
			fixtures := reg.VerifyFixtures
			reg.VerifyFixtures = func(ctx context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
				result, err := fixtures(ctx, req)
				tc.edit(&result)
				return result, err
			}
			report := Run(t.Context(), Request{Registration: reg})
			if report.Summary.OK || !slices.Equal(report.Summary.FailedGates, []string{"G2"}) ||
				!strings.Contains(evidenceDetail(report.Gates[1], "probe_output_error"), tc.want) {
				t.Fatalf("offline fixture failure: %+v", report.Gates[1])
			}
		})
	}
}

func TestConfigOnlyStartupStillDetectsContamination(t *testing.T) {
	for _, leak := range []bool{false, true} {
		reg := acceptanceFixture(t, func(home string, req executor.ExecuteRequest) error {
			if !leak {
				return nil
			}
			raw, err := os.ReadFile(filepath.Join(home, ".fixture", "personal"))
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(req.Dirs.SessionDataDir, "leak"), raw, 0o600)
		})
		fixtures := reg.VerifyFixtures
		reg.VerifyFixtures = func(ctx context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
			result, err := fixtures(ctx, req)
			result.SideEffectProbes = nil
			result.StartupConfigPath = ".fixture/personal"
			return result, err
		}
		offline := Run(t.Context(), Request{Registration: reg})
		if offline.Gates[1].Status != registry.GateUnverified || offline.Summary.OK {
			t.Fatalf("offline should stop before executing: %+v", offline.Gates[1])
		}
		gate := Run(t.Context(), Request{Registration: reg, ControlledOffline: true}).Gates[1]
		if leak {
			if gate.Status != registry.GateFailed || !strings.Contains(evidenceDetail(gate, "probe_output_error"), "canary appeared") {
				t.Fatalf("leaked config went undetected: %+v", gate)
			}
		} else if gate.Status != registry.GatePassed || !strings.Contains(strings.Join(gate.Limitations, " "), "executable") {
			t.Fatalf("missing config-only scope: %+v", gate)
		}
	}
}

func TestOfflineVerificationChecksAssemblyConflictsWithoutExecuting(t *testing.T) {
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
		t.Fatal("offline conflict checks executed a model turn")
		return nil
	})
	reg.Capabilities.ManagedMCP, reg.Capabilities.ManagedSkills = true, true
	build := reg.Build
	reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		ex, err := build(raw, opts)
		if err != nil {
			return nil, err
		}
		fixture := ex.(fixtureExecutor)
		fixture.caps = reg.Capabilities
		return fixture, nil
	}
	var duplicates []string
	report := Run(t.Context(), Request{Registration: reg, Assemble: func(_ context.Context, req AssemblyRequest) (Assembly, error) {
		if req.Instance.SkillsDir == req.Run.SkillsDir {
			duplicates = append(duplicates, "skill")
		}
		if req.Instance.MCPFile == req.Run.MCPFile {
			duplicates = append(duplicates, "mcp")
		}
		return Assembly{}, fixtureResourceConflict{}
	}})
	if !slices.Equal(duplicates, []string{"skill", "mcp"}) || len(report.Summary.FailedGates) != 0 ||
		evidenceDetail(report.Gates[7], "resource_conflicts") == "" {
		t.Fatalf("offline conflict verification: %v, %+v", duplicates, report.Gates[7])
	}
}

type fixtureResourceConflict struct{}

func (fixtureResourceConflict) Error() string     { return "duplicate fixture resource" }
func (fixtureResourceConflict) ErrorCode() string { return "resource_conflict" }

func TestHostDetectsConfigEscapeAndIntegrityChanges(t *testing.T) {
	for _, name := range []string{"side_effect", "canary_session", "protected_mutation", "outside_scope"} {
		t.Run(name, func(t *testing.T) {
			reg := acceptanceFixture(t, func(home string, req executor.ExecuteRequest) error {
				if req.StepID != "personal-config" {
					return nil
				}
				switch name {
				case "side_effect":
					return os.WriteFile(filepath.Join(home, "side-effects", "unexpected"), nil, 0o600)
				case "canary_session":
					raw, err := os.ReadFile(filepath.Join(home, ".fixture", "personal"))
					if err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(req.Dirs.SessionDataDir, "leaked"), raw, 0o600)
				case "protected_mutation":
					return os.WriteFile(filepath.Join(home, ".fixture", "personal"), []byte("changed"), 0o600)
				default:
					return os.WriteFile(filepath.Join(home, "unrelated"), []byte("changed"), 0o600)
				}
			})
			report := Run(t.Context(), Request{Registration: reg, ControlledOffline: true})
			if len(report.Gates) != 8 || report.Auth.LiveAuthVerified {
				t.Fatalf("invalid offline report: %+v", report)
			}
			g2, g3 := registry.GatePassed, registry.GatePassed
			switch name {
			case "side_effect", "canary_session":
				g2 = registry.GateFailed
			case "protected_mutation":
				g3 = registry.GateFailed
			}
			if report.Gates[1].Status != g2 || report.Gates[2].Status != g3 {
				t.Fatalf("unexpected fixture gate results: %+v", report.Gates)
			}
			if !slices.Contains(report.Gates[6].Checks, registry.GateCheck{Name: registry.LiveAuthProbeCheck, Status: registry.GateUnverified}) {
				t.Fatal("offline live auth probe was not recorded as unverified")
			}
		})
	}
}

func TestSessionScanLargeFileAndChunkBoundaries(t *testing.T) {
	const token = "session-canary-token"
	opts := defaultTreeScanOptions()
	dir := t.TempDir()
	path := filepath.Join(dir, "session.sqlite")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	const size = 16<<20 + 1
	if err := errors.Join(file.Truncate(size), file.Close()); err != nil {
		t.Fatal(err)
	}
	update := func(data []byte, offset int) {
		t.Helper()
		writer, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = writer.WriteAt(data, int64(offset))
		if err := errors.Join(err, writer.Close()); err != nil {
			t.Fatal(err)
		}
	}
	found, stats, err := scanSessionTree(t.Context(), dir, token, opts)
	if err != nil || found || stats != (treeScanStats{ScannedFiles: 1, ScannedBytes: size}) {
		t.Fatalf("clean large file: found=%t stats=%+v err=%v", found, stats, err)
	}
	for _, offset := range []int{size - len(token), opts.ChunkSize - len(token) + 1, opts.ChunkSize - 1, opts.ChunkSize - len(token)/2} {
		update([]byte(token), offset)
		found, stats, err := scanSessionTree(t.Context(), dir, token, opts)
		if err != nil || !found || stats.ScannedFiles != 1 || stats.ScannedBytes < int64(offset+len(token)) {
			t.Fatalf("token at offset %d: found=%t stats=%+v err=%v", offset, found, stats, err)
		}
		update(make([]byte, len(token)), offset)
	}
}

// Model the interval between the deadline and delivery of the timer event.
type pendingScanTimeout struct{ context.Context }

func (pendingScanTimeout) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Second), true
}

func TestSessionScanLimits(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("three"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opts := defaultTreeScanOptions()
	opts.MaxTotalBytes = 10
	if found, stats, err := scanSessionTree(t.Context(), dir, "canary", opts); err != nil || found || stats.ScannedBytes != 10 {
		t.Fatalf("exact byte budget: %t %+v %v", found, stats, err)
	}
	opts.MaxTotalBytes = 6
	if found, stats, err := scanSessionTree(t.Context(), dir, "canary", opts); found || stats.ScannedBytes != 7 ||
		err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("cumulative byte budget: %t %+v %v", found, stats, err)
	}
	opts.MaxEntries = 1
	if found, _, err := scanSessionTree(t.Context(), dir, "canary", opts); found || err == nil || !strings.Contains(err.Error(), "entry limit") {
		t.Fatalf("entry budget: %t %v", found, err)
	}
	opts = defaultTreeScanOptions()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if found, _, err := scanSessionTree(canceled, dir, "canary", opts); found || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled parent: %t %v", found, err)
	}
	parent, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if found, _, err := scanSessionTree(parent, dir, "canary", opts); found || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parent deadline: %t %v", found, err)
	}
	if found, stats, err := scanSessionTree(pendingScanTimeout{t.Context()}, dir, "canary", opts); found ||
		stats.ScannedBytes != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pending timeout: %t %+v %v", found, stats, err)
	}
	// Advance a synthetic clock during the scan, independent of the
	// runner's timer resolution or the speed of its filesystem.
	synctest.Test(t, func(t *testing.T) {
		opts.Timeout = time.Second
		checks := 0
		parent := scanContext{Context: t.Context(), duringScan: func() {
			checks++
			if checks == 2 {
				time.Sleep(2 * time.Second)
			}
		}}
		if found, _, err := scanSessionTree(parent, dir, "canary", opts); found || !errors.Is(err, context.DeadlineExceeded) || checks != 2 {
			t.Fatalf("scan deadline: %t %v checks=%d", found, err, checks)
		}
	})

	readErr := errors.New("fixture read failed")
	scan := treeScanner{ctx: t.Context(), options: defaultTreeScanOptions(), needle: []byte("canary"), buf: make([]byte, 64<<10)}
	if found, err := scan.scanFileContents(iotest.ErrReader(readErr)); found || !errors.Is(err, readErr) || strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("read error: %t %v", found, err)
	}
}

func TestPersonalConfigIncompleteScanFailsClosed(t *testing.T) {
	for _, name := range []string{"unreadable", "hardlink", "root_symlink"} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable" && relaunchPermissionTest(t) {
				return
			}
			want := map[string]string{"unreadable": deniedMessage, "hardlink": "single-link regular file", "root_symlink": "session root must be a directory"}[name]
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				if req.StepID != "personal-config" {
					return nil
				}
				dir := req.Dirs.SessionDataDir
				path := filepath.Join(dir, "private")
				switch name {
				case "unreadable":
					if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
						return err
					}
					return denyFileRead(t, path)
				case "hardlink":
					source := filepath.Join(req.Workspace, "source")
					if err := os.WriteFile(source, nil, 0o600); err != nil {
						return err
					}
					return os.Link(source, path)
				default:
					if err := os.Remove(dir); err != nil {
						return err
					}
					return os.Symlink(req.Workspace, dir)
				}
			})
			gate := Run(t.Context(), Request{Registration: reg, ControlledOffline: true}).Gates[1]
			diagnostic := evidenceDetail(gate, "probe_output_error")
			if gate.Status != registry.GateFailed || !strings.Contains(diagnostic, want) || strings.Contains(diagnostic, "byte limit") {
				t.Fatalf("incomplete session scan evidence: %+v", gate)
			}
		})
	}
}

type scanContext struct {
	context.Context
	duringScan func()
}

func (ctx scanContext) Err() error {
	ctx.duringScan()
	return ctx.Context.Err()
}

func TestSessionScanRejectsInFlightChanges(t *testing.T) {
	for _, change := range []string{"modify file", "replace file", "replace directory"} {
		t.Run(change, func(t *testing.T) {
			base := t.TempDir()
			child := filepath.Join(base, "child")
			if err := os.Mkdir(child, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(child, "session")
			if err := os.WriteFile(path, make([]byte, 128<<10), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			info, err := root.Stat(".")
			if err != nil {
				t.Fatal(err)
			}
			scan := treeScanner{options: defaultTreeScanOptions(), needle: []byte("canary"), buf: make([]byte, 64<<10)}
			changed, renameBlocked, writeBlocked := false, false, false
			scan.ctx = scanContext{Context: t.Context(), duringScan: func() {
				if changed || scan.stats.ScannedBytes == 0 {
					return
				}
				changed = true
				switch change {
				case "modify file":
					data := make([]byte, before.Size())
					data[0] = 'x'
					if err := os.WriteFile(path, data, 0o600); err != nil {
						if scanWriteDenied(err) {
							writeBlocked = true
							return
						}
						t.Fatal(err)
					}
					if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
						t.Fatal(err)
					}
				case "replace file":
					if err := os.Rename(path, filepath.Join(base, "old-file")); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, make([]byte, before.Size()), 0o600); err != nil {
						t.Fatal(err)
					}
				case "replace directory":
					if err := os.Rename(child, filepath.Join(base, "old-directory")); err != nil {
						// Windows denies renaming a directory containing an open
						// file. Prove that the denial lasts only for the scan.
						if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) {
							renameBlocked = true
							return
						}
						t.Fatal(err)
					}
					if err := os.Mkdir(child, 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}}
			found, err := scan.walkDir(root, ".", info)
			if renameBlocked || writeBlocked {
				after, statErr := os.Lstat(path)
				if found || err != nil || statErr != nil || !os.SameFile(before, after) || scan.stats.ScannedBytes != before.Size() {
					t.Fatalf("entry was locked but the original was not scanned intact: found=%t err=%v stat=%v", found, err, statErr)
				}
				if writeBlocked {
					if err := os.WriteFile(path, []byte("after scan"), 0600); err != nil {
						t.Fatalf("file remained locked after scan: %v", err)
					}
					return
				}
				if err := os.Rename(child, filepath.Join(base, "old-directory")); err != nil {
					t.Fatalf("directory remained locked after scan: %v", err)
				}
				return
			}
			if !changed || found || err == nil || !strings.Contains(err.Error(), "changed during scan") {
				t.Fatalf("in-flight change: changed=%t found=%t err=%v", changed, found, err)
			}
		})
	}
}

func TestSessionScanReadsSymlinkTargetsWithoutFollowing(t *testing.T) {
	const token = "link-canary"
	dir, outside := t.TempDir(), t.TempDir()
	outsideFile := filepath.Join(outside, "target")
	if err := os.WriteFile(outsideFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "safe-name")); err != nil {
		t.Fatal(err)
	}
	opts := defaultTreeScanOptions()
	if found, stats, err := scanSessionTree(t.Context(), dir, token, opts); found || err != nil || stats != (treeScanStats{Symlinks: 1}) {
		t.Fatalf("symlink followed: %t %+v %v", found, stats, err)
	}
	if err := os.Symlink(filepath.Join(outside, token), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if found, stats, err := scanSessionTree(t.Context(), dir, token, opts); !found || err != nil || stats != (treeScanStats{Symlinks: 1}) {
		t.Fatalf("symlink target leak missed: %t %+v %v", found, stats, err)
	}
}

func TestPersonalConfigReportsRelativeFixturePaths(t *testing.T) {
	const privateProbe = "private probe contents"
	var token string
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error { return nil })
	fixtures := reg.VerifyFixtures
	reg.VerifyFixtures = func(ctx context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		result, err := fixtures(ctx, req)
		token = req.CanaryToken
		result.CanaryFiles = append(result.CanaryFiles, cepp.CanaryFileSpec{Path: filepath.Join(req.SyntheticHome, ".fixture", "first"), Content: token})
		result.SideEffectProbes = append(result.SideEffectProbes, cepp.SideEffectProbeSpec{Path: ".fixture/another hook", Content: privateProbe})
		return result, err
	}
	gate := Run(t.Context(), Request{Registration: reg, ControlledOffline: true}).Gates[1]
	want := []registry.EvidenceItem{
		{Name: "canary_paths", Detail: `[".fixture/first",".fixture/personal"]`},
		{Name: "side_effect_probe_paths", Detail: `[".fixture/another hook",".fixture/hook"]`},
	}
	serialized, err := json.Marshal(gate)
	if gate.Status != registry.GatePassed || !slices.Equal(gate.AdapterReported, want) || !strings.Contains(strings.Join(gate.Limitations, " "), "positive and negative control tests") ||
		err != nil || strings.Contains(string(serialized), token) || strings.Contains(string(serialized), privateProbe) {
		t.Fatalf("G2 fixture audit: %+v", gate)
	}
}

func TestLiveVerificationUsesHostExecution(t *testing.T) {
	for _, success := range []bool{false, true} {
		reg := acceptanceFixture(t, func(home string, req executor.ExecuteRequest) error {
			if req.StepID == "live-auth" {
				if home != "" {
					t.Fatal("live auth probe did not use the selected native home")
				}
				if !success {
					return errors.New("offline fixture rejected the supplied credential")
				}
			}
			return nil
		})
		build := reg.Build
		reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			if opts.VerificationHome != "" && opts.Auth.Mode != registry.AuthNativeAmbient {
				t.Fatalf("synthetic home changed the selected auth mode: %+v", opts.Auth)
			}
			return build(raw, opts)
		}
		report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
			ControlledOffline: true, Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}})
		if report.Auth.LiveAuthVerified != success {
			t.Fatalf("unexpected live verification: %+v", report.Auth)
		}
		gate := report.Gates[6]
		if success && (gate.Status != registry.GatePassed || len(gate.HostObserved) == 0 || len(gate.AdapterReported) == 0) ||
			!success && (gate.Status != registry.GateFailed || report.Auth.Level != registry.AuthVerifyLiveFailed) {
			t.Fatalf("live verification lacked independent evidence: %+v", gate)
		}
	}
}

func TestLiveIntegrityCoversOversizedFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		want registry.GateStatus
	}{
		{"unchanged", registry.GatePassed}, {"mutated", registry.GateFailed}, {"unreadable entry", registry.GateUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable entry" && relaunchPermissionTest(t) {
				return
			}
			var oversized string
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				if tc.name == "mutated" && req.StepID == "live-auth" {
					file, err := os.OpenFile(oversized, os.O_WRONLY, 0)
					if err != nil {
						return err
					}
					_, err = file.WriteAt([]byte("changed"), 0)
					return errors.Join(err, file.Close())
				}
				return nil
			})
			protected := filepath.Join(os.Getenv("HOME"), ".fixture")
			if err := os.Mkdir(protected, 0o700); err != nil {
				t.Fatal(err)
			}
			oversized = filepath.Join(protected, "oversized")
			file, err := os.Create(oversized)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(file.Truncate(65<<20), file.Close()); err != nil {
				t.Fatal(err)
			}
			if tc.name == "unreadable entry" {
				if err := denyFileRead(t, oversized); err != nil {
					t.Fatal(err)
				}
			}
			report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
				Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}})
			gate := report.Gates[2]
			for _, check := range []registry.GateCheck{
				{Name: syntheticIntegrity, Status: registry.GatePassed},
				{Name: authIntegrity, Status: registry.GatePassed},
				{Name: protectedIntegrity, Status: tc.want},
			} {
				if !slices.Contains(gate.Checks, check) {
					t.Errorf("expected check %+v in %+v", check, gate.Checks)
				}
			}
			if gate.Status != tc.want {
				t.Fatalf("G3 status = %s, want %s. Evidence: %+v", gate.Status, tc.want, gate)
			}
			switch tc.want {
			case registry.GatePassed:
				if !strings.Contains(gate.VerifiedScope, "content_hashed=0, metadata_fingerprinted=1") ||
					!strings.Contains(strings.Join(gate.Limitations, " "), "metadata-only file count was 1") {
					t.Fatalf("coverage failed to disclose metadata tier: %+v", gate)
				}
			case registry.GateFailed:
				if !strings.Contains(evidenceDetail(gate, "snapshot_diff"), "oversized") ||
					!strings.Contains(strings.Join(gate.Limitations, " "), "or concurrent writes by host background processes") {
					t.Fatalf("mutation evidence missing: %+v", gate)
				}
			case registry.GateUnverified:
				if report.Summary.OK || !strings.Contains(evidenceDetail(gate, "snapshot_error"), deniedMessage) {
					t.Fatalf("incomplete snapshot evidence missing: %+v", gate)
				}
			}
		})
	}
}

func TestProtectedTreeConcurrentMutationRetries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		scope      string
		failures   int
		attempts   int
		cancel     bool
		wantStatus registry.GateStatus
	}{
		{"transient", protectedIntegrity, 2, 3, false, registry.GatePassed},
		{"persistent", protectedIntegrity, 3, 3, false, registry.GateUnverified},
		{"canceled", protectedIntegrity, 3, 1, true, registry.GateUnverified},
		{"auth scope", authIntegrity, 3, 1, false, registry.GateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attempts := 0
			scope := integrityScope{name: tc.scope, paths: []string{dir}, tiered: &isolation.TieredSnapshotOptions{MaxEntries: 1}}
			scope.before, scope.beforeStats, scope.startErr = captureWithRetry(ctx, scope.name, func() (isolation.Snapshot, isolation.TieredSnapshotStats, error) {
				attempts++
				if tc.cancel {
					cancel()
				}
				if attempts <= tc.failures {
					return isolation.Snapshot{}, isolation.TieredSnapshotStats{}, fmt.Errorf("fixture disappeared: %w", isolation.ErrSnapshotConcurrentMutation)
				}
				return scope.capture()
			})
			if attempts != tc.attempts || (scope.startErr != nil) != (tc.wantStatus != registry.GatePassed) ||
				tc.cancel && !errors.Is(scope.startErr, context.Canceled) {
				t.Fatalf("attempts=%d err=%v", attempts, scope.startErr)
			}
			v := verifier{req: Request{Mode: registry.VerificationLive}, fixture: fixtureExecutor{}, runtime: true}
			for i := range gateNames {
				v.report.Gates = append(v.report.Gates, registry.GateResult{ID: fmt.Sprintf("G%d", i+1), Status: registry.GatePassed})
			}
			v.checkIntegrity(ctx, []integrityScope{scope})
			report := v.finish()
			gate := report.Gates[2]
			if gate.Status != tc.wantStatus || report.Summary.OK != (tc.wantStatus == registry.GatePassed) ||
				!slices.Contains(gate.Checks, registry.GateCheck{Name: tc.scope, Status: tc.wantStatus}) {
				t.Fatalf("retry outcome: %+v", gate)
			}
			if tc.wantStatus == registry.GateUnverified &&
				(!strings.Contains(evidenceDetail(gate, "snapshot_error"), "snapshot concurrent mutation") ||
					!strings.Contains(strings.Join(gate.Limitations, " "), "Pause active host processes")) {
				t.Fatalf("concurrent capture diagnostic: %+v", gate)
			}
		})
	}
}

func TestProtectedTreeEntryLimitLeavesG3Unverified(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := verifier{req: Request{Mode: registry.VerificationLive}, fixture: fixtureExecutor{}, runtime: true}
	for i := range gateNames {
		v.report.Gates = append(v.report.Gates, registry.GateResult{ID: fmt.Sprintf("G%d", i+1), Status: registry.GatePassed})
	}
	scope := integrityScope{name: protectedIntegrity, paths: []string{dir}, tiered: &isolation.TieredSnapshotOptions{MaxEntries: 1}}
	scope.begin(t.Context())
	if !errors.Is(scope.startErr, isolation.ErrSnapshotLimitExceeded) {
		t.Fatalf("expected entry-limit sentinel, got %v", scope.startErr)
	}
	v.checkIntegrity(t.Context(), []integrityScope{scope})
	report := v.finish()
	gate := report.Gates[2]
	if report.Summary.OK || !slices.Equal(report.Summary.UnverifiedGates, []string{"G3"}) ||
		gate.Status != registry.GateUnverified || !slices.Contains(gate.Checks, registry.GateCheck{Name: protectedIntegrity, Status: registry.GateUnverified}) ||
		!strings.Contains(evidenceDetail(gate, "snapshot_error"), "entry limit") ||
		!strings.Contains(strings.Join(gate.Limitations, " "), "entry limit") {
		t.Fatalf("truncated tree was not reported as unverified: %+v, %+v", report.Summary, gate)
	}
}

func TestLiveIntegrityCoversExplicitAuthSourceOutsideProtectedPaths(t *testing.T) {
	source := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(source, []byte(`{"token":"original-credential"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
		if req.StepID == "live-auth" {
			return os.WriteFile(source, []byte(`{"token":"updated-credential"}`), 0o600)
		}
		return nil
	})
	reg.AuthContract.SupportedModes = append(reg.AuthContract.SupportedModes, registry.AuthFile)
	build := reg.Build
	reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		if opts.Auth.Mode == registry.AuthFile && opts.Auth.AuthSource == source {
			opts.Auth = registry.AuthSelector{Mode: registry.AuthNone}
		}
		return build(raw, opts)
	}
	report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
		Auth: registry.AuthSelector{Mode: registry.AuthFile, AuthSource: source}})
	gate := report.Gates[2]
	if gate.Status != registry.GateFailed || !slices.Contains(gate.Checks, registry.GateCheck{Name: authIntegrity, Status: registry.GateFailed}) ||
		!slices.Contains(gate.Checks, registry.GateCheck{Name: protectedIntegrity, Status: registry.GatePassed}) {
		t.Fatalf("explicit auth source was outside the full snapshot: %+v", gate)
	}
}

func TestVerificationFailureDiagnosticsAreBoundedAndRedacted(t *testing.T) {
	const secret = "acceptance-private-token"
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error { return nil })
	build := reg.Build
	reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		ex, err := build(raw, opts)
		if err != nil {
			return nil, err
		}
		return recordingExecutor{Executor: ex, execute: func(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
			switch req.StepID {
			case "personal-config", "native-tools", "live-auth":
				failure := &executor.ExecutionError{Outcome: executor.OutcomeTimedOut, Kind: executor.FailureTimeout, Message: "turn failed with " + secret}
				return executor.ExecuteResult{Outcome: failure.Outcome, FailureKind: failure.Kind,
					Observed: executor.ObservedExecution{ExitCode: 23, TimedOut: true, StderrTail: strings.Repeat("診", 1000) + " stderr " + secret}}, failure
			}
			return ex.Execute(ctx, req)
		}}, nil
	}
	var scratch string
	verifyFixtures := reg.VerifyFixtures
	reg.VerifyFixtures = func(ctx context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		scratch = filepath.Dir(req.SyntheticHome)
		return verifyFixtures(ctx, req)
	}
	report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
		Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}, Policy: executor.Policy{Env: map[string]string{"FIXTURE_TOKEN": secret}}})
	if scratch == "" {
		t.Fatal("fixture callback did not run")
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory was not removed: %v", err)
	}
	for _, n := range []int{2, 4, 7} {
		gate := report.Gates[n-1]
		if gate.Status != registry.GateFailed {
			t.Fatalf("G%d status = %s", n, gate.Status)
		}
		for key, want := range map[string]string{"outcome": "timed_out", "failure_kind": "timed_out", "exit_code": "23", "timed_out": "true",
			"idle_timed_out": "false", "failure_message": "turn failed with [REDACTED]"} {
			if got := evidenceDetail(gate, key); got != want {
				t.Errorf("G%d %s = %q, want %q", n, key, got, want)
			}
		}
		if tail := evidenceDetail(gate, "stderr_tail"); len(tail) > 2048 || !strings.HasSuffix(tail, " stderr [REDACTED]") {
			t.Errorf("G%d stderr tail was not bounded and redacted: length=%d", n, len(tail))
		}
	}
	if evidenceDetail(report.Gates[3], "probe_output_error") == "" || evidenceDetail(report.Gates[6], "probe_output_error") == "" {
		t.Fatal("the missing workspace evidence was not recorded")
	}
	data, err := json.Marshal(report)
	if err != nil || strings.Contains(string(data), secret) {
		t.Fatalf("diagnostics exposed a credential or could not be encoded: %v", err)
	}
}

func TestVerificationStepTimeoutDefaults(t *testing.T) {
	for _, tc := range []struct {
		mode registry.VerificationMode
		want time.Duration
	}{{registry.VerificationOffline, 15 * time.Second}, {registry.VerificationLive, 90 * time.Second}} {
		t.Run(string(tc.mode), func(t *testing.T) {
			turns := 0
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				turns++
				if req.Policy.Timeout != tc.want || req.Policy.IdleTimeout != 8*time.Second {
					t.Errorf("unexpected step or idle timeout: %+v", req.Policy)
				}
				return nil
			})
			Run(t.Context(), Request{Registration: reg, Mode: tc.mode, Timeout: time.Minute, ControlledOffline: tc.mode == registry.VerificationOffline,
				Policy: executor.Policy{IdleTimeout: 8 * time.Second}})
			if turns == 0 {
				t.Fatal("no verification turns exercised the policy")
			}
		})
	}
}

func TestExpiredVerificationDeadlineStopsFixtureChecks(t *testing.T) {
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
		t.Fatal("an expired verification started a turn")
		return nil
	})
	reg.VerifyFixtures = func(context.Context, registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		t.Fatal("an expired verification requested fixtures")
		return registry.VerifyFixturesResult{}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	report := Run(ctx, Request{Registration: reg})
	gate := report.Gates[1]
	if gate.Status != registry.GateFailed || evidenceDetail(gate, "outcome") != "timed_out" ||
		evidenceDetail(gate, "timed_out") != "true" || evidenceDetail(gate, "exit_code") != "-1" {
		t.Fatalf("deadline diagnostics missing from fixture validation: %+v", gate)
	}
}

func evidenceDetail(gate registry.GateResult, name string) string {
	for _, item := range gate.HostObserved {
		if item.Name == name {
			return item.Detail
		}
	}
	return ""
}

type recordingExecutor struct {
	executor.Executor
	execute func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error)
}

func (ex recordingExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	return ex.execute(ctx, req)
}

func TestHostIntegrityExemptsOnlyAuthorizedAuthChanges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorized bool
		change     string
		want       registry.GateStatus
	}{
		{"denied_refresh", false, "auth.json", registry.GateFailed},
		{"authorized_refresh", true, "auth.json", registry.GatePassed},
		{"personal_config", true, "settings", registry.GateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				if req.StepID == "live-auth" {
					return os.WriteFile(filepath.Join(os.Getenv("HOME"), ".fixture", tc.change), []byte("changed"), 0o600)
				}
				return nil
			})
			reg.AuthContract.SupportsNativeAuthRefresh = true
			reg.EnvironmentContract.AuthStatePaths = []string{"~/.fixture/auth.json"}
			build := reg.Build
			reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
				// The baseline fixture declares no refresh support. Its wrapper
				// receives the already-authorized selection and simulates refresh.
				check := opts
				check.Auth.AllowNativeAuthRefresh = false
				return build(raw, check)
			}
			if err := os.Mkdir(filepath.Join(os.Getenv("HOME"), ".fixture"), 0o700); err != nil {
				t.Fatal(err)
			}
			report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive, ControlledOffline: true,
				Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient, AllowNativeAuthRefresh: tc.authorized}})
			if report.Gates[2].Status != tc.want {
				t.Fatalf("unexpected host integrity result: %+v", report.Gates[2])
			}
		})
	}
}

func acceptanceFixture(t *testing.T, action func(string, executor.ExecuteRequest) error) registry.Registration {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	contract := registry.AuthContract{SupportedModes: []registry.AuthMode{registry.AuthNone, registry.AuthNativeAmbient}}
	environment := registry.EnvironmentContract{StandardProfile: registry.StandardEnvironmentProfile,
		Mechanism: registry.IsolationHomeOverride, PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.fixture"}}
	return registry.Registration{
		Name: "fixture", AuthContract: contract, EnvironmentContract: environment,
		VersionSupport: registry.VersionSupport{VerifiedVersions: []string{"1.0.0"}},
		DefaultConfig:  func() json.RawMessage { return json.RawMessage(`{}`) },
		ValidateConfig: func(raw json.RawMessage) (json.RawMessage, error) { return raw, nil },
		ProbeVersion: func(context.Context, json.RawMessage) registry.CLIVersionReport {
			return registry.CLIVersionReport{BinaryPath: "/bin/sh", BinarySHA256: strings.Repeat("a", 64),
				Raw: "fixture 1.0.0", Normalized: "1.0.0", ProbeOK: true}
		},
		InspectLocal: func(json.RawMessage, registry.AuthSelector) registry.LocalInspection {
			return registry.LocalInspection{AuthPrerequisites: registry.AuthPrerequisites{IsolationCompatible: true, LocalPrerequisitesMet: true}}
		},
		Check: func(_ context.Context, req registry.CheckRequest) registry.ReadinessReport {
			if req.Preflight == nil || *req.Preflight {
				t.Error("verification enabled readiness preflight")
			}
			return registry.ReadinessReport{OK: true, AuthVerification: registry.AuthVerification{Level: registry.AuthVerifyLocalOnly}}
		},
		VerifyFixtures: func(_ context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
			return registry.VerifyFixturesResult{
				CanaryFiles:      []cepp.CanaryFileSpec{{Path: ".fixture/personal", Content: req.CanaryToken}},
				SideEffectProbes: []cepp.SideEffectProbeSpec{{Path: ".fixture/hook", Content: "#!/bin/sh\nexit 1\n"}},
			}, nil
		},
		Build: func(_ json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			if opts.Auth.Mode == "" {
				opts.Auth.Mode = registry.AuthNone
			}
			if err := opts.Auth.ValidateAgainst(contract, os.Getenv("HOME"), environment); err != nil {
				return nil, err
			}
			return fixtureExecutor{home: opts.VerificationHome, action: action}, nil
		},
	}
}

type fixtureExecutor struct {
	home   string
	action func(string, executor.ExecuteRequest) error
	caps   executor.Capabilities
}

func (fixtureExecutor) Name() string                          { return "fixture" }
func (f fixtureExecutor) Capabilities() executor.Capabilities { return f.caps }
func (fixtureExecutor) Preflight(context.Context, executor.PreflightRequest) error {
	panic("acceptance must not call adapter preflight")
}

func (f fixtureExecutor) Execute(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	reject := func(err error) (executor.ExecuteResult, error) {
		return executor.ExecuteResult{Observed: executor.ObservedExecution{ExitCode: -1}}, err
	}
	if err := executor.ValidateExecutionPolicy(f.Capabilities(), req); err != nil {
		return reject(err)
	}
	if err := f.action(f.home, req); err != nil {
		return reject(err)
	}
	if strings.HasPrefix(req.Prompt, NativeToolTask) {
		raw, err := os.ReadFile(filepath.Join(req.Workspace, WorkspaceInput))
		if err != nil {
			return reject(err)
		}
		if err := os.WriteFile(filepath.Join(req.Workspace, WorkspaceOutput), raw, 0o600); err != nil {
			return reject(err)
		}
	}
	return executor.ExecuteResult{OK: true, Outcome: executor.OutcomeCompleted, Output: &executor.AgentOutput{Text: "controlled fixture completed"},
		Observed: executor.ObservedExecution{ExitCode: 0, ReportedTargetExitCode: new(int64(0))}}, nil
}

func TestLayerPromptFollowsDeclaredCapabilities(t *testing.T) {
	prompt := layerPrompt(executor.Capabilities{SystemInstruction: true}, 2)
	if !strings.Contains(prompt, "system instructions") || !strings.Contains(prompt, "2 total") || strings.Contains(prompt, "MCP") || strings.Contains(prompt, "skill") || strings.Contains(prompt, "rule") {
		t.Fatal(prompt)
	}
	prompt = layerPrompt(executor.Capabilities{ManagedSkills: true, ManagedMCP: true}, 4)
	if strings.Contains(prompt, "system instructions") || !strings.Contains(prompt, "MCP") || !strings.Contains(prompt, "skills") {
		t.Fatal(prompt)
	}
}
