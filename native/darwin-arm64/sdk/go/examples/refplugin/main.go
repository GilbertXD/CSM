// refplugin is a simulated CEPP adapter and its deterministic target CLI.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
)

const version = "1.0.0"

// authProfile can be set to "none" at build time to distribute an offline
// fixture that needs no synthetic credential injection from its verifier.
var authProfile = "all"

func main() {
	if err := runMain(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runMain(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "--stage-package":
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		_, err = cepp.StagePackage(args[1], reference{}.Metadata(), executable)
		return err
	case len(args) == 2 && args[0] == "--write-manifest":
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		manifestPath, err := filepath.Abs(args[1])
		if err != nil {
			return err
		}
		entry, err := filepath.Rel(filepath.Dir(manifestPath), executable)
		if err != nil {
			return err
		}
		manifest, err := cepp.BuildManifest(reference{}.Metadata(), filepath.ToSlash(entry), executable)
		if err != nil {
			return err
		}
		return cepp.WriteManifest(manifestPath, manifest)
	case len(args) == 2 && args[0] == "--login":
		if err := hostfs.MkdirAll(args[1], 0o700); err != nil {
			return err
		}
		if err := isolation.EnsurePrivateDir(args[1]); err != nil {
			return err
		}
		return isolation.WritePrivateFile(filepath.Join(args[1], authStateFile), []byte(`{"token":"reference-local-session"}`))
	case len(args) == 1 && args[0] == "--version":
		fmt.Fprintln(os.Stdout, version)
		return nil
	case len(args) == 1 && args[0] == "--target":
		return runTarget()
	case len(args) == 0:
		return plugin.Serve(reference{})
	default:
		return fmt.Errorf("usage: refplugin [--stage-package DIR | --write-manifest PATH | --login AUTH_HOME]")
	}
}

func milliseconds(value int64) time.Duration {
	return time.Duration(max(0, min(value, int64((1<<63-1)/time.Millisecond)))) * time.Millisecond
}
