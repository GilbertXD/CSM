package plugintest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// Compile a self-contained, shell-free fixture. Only the test utility needs Go.
// Quoted Go literals keep every fixture value data, including shell syntax.
func (f FakeCLI) build(dir string) (string, error) {
	dst := filepath.Join(dir, "fake-cli.exe")
	if _, err := os.Lstat(dst); err == nil {
		return "", os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	tmp, err := hostfs.MkdirTemp("", "csm-fixture-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	source := windowsFixture + fmt.Sprintf("\nconst version = %q\nvar lines = %#v\n", f.Version, f.Lines)
	if err := os.WriteFile(filepath.Join(tmp, "main.go"), []byte(source), 0600); err != nil {
		return "", err
	}
	cmd := exec.Command("go", "build", "-o", "fake-cli.exe", "main.go")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local",
		"CGO_ENABLED=0", "GOPROXY=off", "GOOS=windows", "GOARCH="+runtime.GOARCH)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build native FakeCLI: %w: %s", err, out)
	}
	if err := isolation.CopyPrivateFile(filepath.Join(tmp, "fake-cli.exe"), dst); err != nil {
		return "", err
	}
	return dst, nil
}

const windowsFixture = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func arg(i int) string {
	if i >= len(os.Args) {
		os.Exit(2)
	}
	return os.Args[i]
}

func check(err error) {
	if err != nil {
		os.Exit(1)
	}
}

func main(){
	switch arg(1) {
	case "--version":
		fmt.Println(version)
	case "auth":
		var path string
		switch arg(2) {
		case "none": return
		case "native_ambient": path = filepath.Join(os.Getenv("HOME"),".fake-cli","session")
		case "auth_file": path = arg(3)
		case "isolated_login": path = filepath.Join(arg(3),"session")
		case "env_var":
			if os.Getenv(arg(3))=="" { os.Exit(1) }
			return
		default: os.Exit(2)
		}
		f, err := os.Open(path)
		check(err)
		check(f.Close())
	case "env":
		v, ok := os.LookupEnv(arg(2))
		if !ok { os.Exit(1) }
		fmt.Println(v)
	case "canary":
		data,err := os.ReadFile(arg(2))
		check(err)
		os.Stdout.Write(data)
	case "stream":
		for _, line := range lines {
			fmt.Println(line)
			fmt.Fprintln(os.Stderr,line)
		}
	case "slow":
		d := time.Minute
		if len(os.Args)>2 {
			var err error
			d,err = time.ParseDuration(arg(2)+"s")
			check(err)
		}
		fmt.Println("ready")
		time.Sleep(d)
	case "session":
		switch arg(2) {
		case "new":
			file,err:=os.OpenFile(arg(3),os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600)
			check(err)
			_,err = fmt.Fprintln(file,"session-1")
			check(err)
			check(file.Close())
		case "continue","recover_turn":
		default: os.Exit(2)
		}
		data, err := os.ReadFile(arg(3))
		check(err)
		if len(data)==0 { os.Exit(1) }
		os.Stdout.Write(data)
	default: os.Exit(2)
	}
}
`
