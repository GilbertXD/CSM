package auth

import (
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const maxAuthFileSize = 1 << 20

// ReadAuthFile reads a bounded regular credential file without following a
// symlink at the file itself.
func ReadAuthFile(path string) ([]byte, error) {
	f, err := isolation.OpenNoFollowRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAuthFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAuthFileSize {
		return nil, errors.New("auth file exceeds size limit")
	}
	return data, nil
}

// StageAuthFileIfMissing publishes a complete private copy without replacing
// an existing file, including one refreshed by the CLI during staging.
func StageAuthFileIfMissing(srcPath, dstPath string) (bool, error) {
	exists := func() (bool, error) {
		info, err := os.Lstat(dstPath)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !hostfs.PrivateFile(dstPath, info) {
			return false, errors.New("existing auth file must be a private 0600 regular file")
		}
		return true, nil
	}
	if present, err := exists(); present || err != nil {
		return false, err
	}
	data, err := ReadAuthFile(srcPath)
	if err != nil {
		return false, err
	}
	tmp, err := hostfs.OpenFile(filepath.Join(filepath.Dir(dstPath), ".auth-"+rand.Text()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return false, err
	}
	if err := publishAuth(tmp.Name(), dstPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			_, err = exists()
		}
		return false, err
	}
	return true, nil
}

// FilterDotEnv returns only the allowed assignments. Duplicate allowed names
// are rejected to avoid ambiguity. Values are treated literally.
func FilterDotEnv(raw []byte, allowKeys []string) (map[string]string, error) {
	if len(raw) > maxAuthFileSize || strings.ContainsRune(string(raw), 0) {
		return nil, errors.New("invalid dotenv input")
	}
	allowed := make(map[string]bool, len(allowKeys))
	for _, name := range allowKeys {
		if isolation.ValidateEnvVarName(name) != nil {
			return nil, errors.New("invalid allowed dotenv name")
		}
		allowed[name] = true
	}
	result := make(map[string]string)
	err := isolation.WalkDotEnv(string(raw), func(name, value string) error {
		if allowed[name] {
			if _, found := result[name]; found {
				return errors.New("duplicate allowed dotenv name")
			}
			result[name] = value
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// WriteFilteredDotEnv creates a private 0600 dotenv file without overwriting
// existing state. Its quoted values round-trip through FilterDotEnv.
func WriteFilteredDotEnv(path string, values map[string]string) error {
	var result strings.Builder
	escape := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t")
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if isolation.ValidateEnvVarName(name) != nil || strings.ContainsRune(values[name], 0) {
			return errors.New("invalid dotenv assignment")
		}
		result.WriteString(name + "=\"" + escape.Replace(values[name]) + "\"\n")
	}
	if result.Len() > maxAuthFileSize {
		return errors.New("dotenv exceeds size limit")
	}
	return isolation.WritePrivateFile(path, []byte(result.String()))
}
