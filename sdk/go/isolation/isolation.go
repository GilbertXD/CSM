// Package isolation provides filesystem and environment checks for executor
// hosts and adapters.
package isolation

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// ExpandProtectedHostPath validates a declaration and expands it against the
// provided home. Callers can use either the real home or a synthetic home.
func ExpandProtectedHostPath(homeDir, entry string) (string, error) {
	relative, ok := strings.CutPrefix(entry, "~/")
	if !ok || !fs.ValidPath(relative) || relative == "." ||
		strings.EqualFold(relative, ".csm") || strings.ContainsAny(relative, "\\\x00\r\n") {
		return "", fmt.Errorf("invalid protected host path %q", entry)
	}
	if !filepath.IsAbs(homeDir) {
		return "", errors.New("home directory must be absolute")
	}
	return filepath.Join(homeDir, filepath.FromSlash(relative)), nil
}

func ValidateProtectedHostPaths(entries []string) error {
	for _, entry := range entries {
		if _, err := ExpandProtectedHostPath(string(filepath.Separator), entry); err != nil {
			return err
		}
	}
	return nil
}

// ValidateIsolatedPath checks containment in both directions, using both the
// declared paths and their resolved filesystem locations. A target may be
// beneath homeDir, including beneath its .csm directory.
func ValidateIsolatedPath(target, homeDir string, protectedHostPaths []string, forbidden ...string) error {
	if target == "" {
		return errors.New("isolated path is required")
	}
	if !filepath.IsAbs(homeDir) {
		return errors.New("home directory must be absolute")
	}
	target, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	resolved, err := resolvePath(target)
	if err != nil {
		return err
	}
	home, err := resolvePath(filepath.Clean(homeDir))
	if err != nil {
		return err
	}
	if equalPath(target, filepath.Clean(homeDir)) || equalPath(resolved, home) {
		return errors.New("isolated path must differ from the home directory")
	}
	paths := slices.Clone(forbidden)
	for _, entry := range protectedHostPaths {
		path, err := ExpandProtectedHostPath(homeDir, entry)
		if err != nil {
			return err
		}
		paths = append(paths, path)
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		other, err := resolvePath(absolute)
		if err != nil {
			return err
		}
		if pathsOverlap(target, absolute) || pathsOverlap(resolved, other) {
			return fmt.Errorf("isolated path overlaps %q", path)
		}
	}
	return nil
}

// resolvePath resolves all existing components and preserves any missing
// suffix. A dangling symlink fails resolution.
func resolvePath(path string) (string, error) {
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			if len(suffix) > 0 {
				info, statErr := os.Stat(resolved)
				if statErr != nil {
					return "", statErr
				}
				if !info.IsDir() {
					return "", fmt.Errorf("%q must be a directory", resolved)
				}
			}
			slices.Reverse(suffix)
			return filepath.Join(append([]string{resolved}, suffix...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if _, statErr := os.Lstat(path); !errors.Is(statErr, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		suffix = append(suffix, filepath.Base(path))
		path = parent
	}
}

func equalSpelling(a, b string) bool {
	return a == b || (runtime.GOOS == "darwin" && strings.EqualFold(a, b))
}

func equalPath(a, b string) bool {
	if equalSpelling(a, b) {
		return true
	}
	left, leftErr := os.Stat(a)
	right, rightErr := os.Stat(b)
	return leftErr == nil && rightErr == nil && os.SameFile(left, right)
}

func pathsOverlap(a, b string) bool {
	return pathContains(a, b, equalPath) || pathContains(b, a, equalPath)
}

func pathContains(parent, path string, equal func(string, string) bool) bool {
	for {
		if equal(parent, path) {
			return true
		}
		next := filepath.Dir(path)
		if next == path {
			return false
		}
		path = next
	}
}

func singleLinkRegular(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && ok && stat.Nlink == 1
}

// OpenNoFollowRegular opens a single-link regular file for reading and rejects
// symlinks at the file itself, special files, and replacement during open.
func OpenNoFollowRegular(path string) (*os.File, error) {
	return openRegular(path, os.Lstat, os.OpenFile)
}

func openRegular(path string, lstat func(string) (fs.FileInfo, error), open func(string, int, fs.FileMode) (*os.File, error)) (*os.File, error) {
	info, err := lstat(path)
	if err != nil {
		return nil, err
	}
	if !singleLinkRegular(info) {
		return nil, fmt.Errorf("%q must be a single-link regular file", path)
	}
	file, err := open(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !singleLinkRegular(opened) || !os.SameFile(info, opened) {
		file.Close()
		return nil, fmt.Errorf("file %q changed while opening", path)
	}
	return file, nil
}

// CopyPrivateFile creates a new 0600 copy. Both paths must name regular files
// directly. An existing destination is rejected.
func CopyPrivateFile(source, destination string) error {
	input, err := OpenNoFollowRegular(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	err = output.Chmod(0o600)
	if err == nil {
		_, err = io.Copy(output, input)
	}
	if err = errors.Join(err, output.Close()); err != nil {
		return errors.Join(err, os.Remove(destination))
	}
	return nil
}

// EnsurePrivateDir creates a 0700 directory under an existing parent, or
// verifies the mode and type of an existing directory.
func EnsurePrivateDir(path string) error {
	if path == "" {
		return errors.New("private directory path is required")
	}
	path = filepath.Clean(path)
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode() != os.ModeDir|0o700 {
		return fmt.Errorf("%q must be a private 0700 directory", path)
	}
	return nil
}

var (
	envVarName          = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	inlineDotenvComment = regexp.MustCompile("[ \t]+#")
	proxyHostLabel      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

func ValidateEnvVarName(name string) error {
	if !envVarName.MatchString(name) {
		return fmt.Errorf("invalid environment variable name %q", name)
	}
	return nil
}

// ValidateEnvVar checks a user-supplied variable against host-owned settings,
// including any adapter-specific redirect variables and selected auth variable.
func ValidateEnvVar(name string, reserved ...string) error {
	if err := ValidateEnvVarName(name); err != nil {
		return err
	}
	upper := strings.ToUpper(name)
	switch upper {
	case "PATH", "HOME", "TMPDIR", "SHELL", "ENV", "BASH_ENV", "IFS":
		return fmt.Errorf("reserved environment variable %q", name)
	}
	for _, prefix := range []string{"LD_", "DYLD_", "CSM_"} {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("reserved environment variable %q", name)
		}
	}
	for _, extra := range reserved {
		if strings.EqualFold(name, extra) {
			return fmt.Errorf("reserved environment variable %q", name)
		}
	}
	return nil
}

// IsProxyEnvName recognizes the standard upper- and lowercase proxy names.
func IsProxyEnvName(name string) bool {
	switch name {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy":
		return true
	}
	return false
}

// ValidateSafeProxyEnvValue accepts credential-free proxy URLs and no_proxy
// lists. Errors never include the supplied value.
func ValidateSafeProxyEnvValue(name, value string) error {
	if !IsProxyEnvName(name) {
		return errors.New("unrecognized proxy environment variable")
	}
	if value == "" || strings.ContainsAny(value, "%?#@\\") || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return errors.New("proxy value is empty or contains unsafe characters")
	}
	if strings.EqualFold(name, "NO_PROXY") {
		for token := range strings.SplitSeq(value, ",") {
			if !validNoProxyToken(token) {
				return errors.New("no_proxy must be a comma-separated list of hosts, IP addresses, CIDR prefixes or wildcards")
			}
		}
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") ||
		!validProxyHost(parsed.Hostname()) || strings.HasSuffix(parsed.Host, ":") ||
		strings.Contains(parsed.Hostname(), ":") != strings.HasPrefix(parsed.Host, "[") ||
		(parsed.Port() != "" && !validProxyPort(parsed.Port())) {
		return errors.New("proxy URL must contain a valid host and optional port without credentials")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
		return nil
	}
	return errors.New("proxy URL scheme must be http, https, socks5 or socks5h")
}

func validNoProxyToken(token string) bool {
	if token == "*" {
		return true
	}
	if strings.HasPrefix(token, "*.") {
		token = token[1:]
	}
	if _, err := netip.ParsePrefix(token); err == nil {
		return true
	}
	if host, port, err := net.SplitHostPort(token); err == nil {
		return strings.Contains(host, ":") == strings.HasPrefix(token, "[") &&
			validProxyHost(strings.TrimPrefix(host, ".")) && validProxyPort(port)
	}
	if address, ok := strings.CutPrefix(token, "["); ok {
		address, ok = strings.CutSuffix(address, "]")
		ip, err := netip.ParseAddr(address)
		return ok && err == nil && ip.Is6()
	}
	return validProxyHost(strings.TrimPrefix(token, "."))
}

func validProxyHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !proxyHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validProxyPort(port string) bool {
	number, err := strconv.ParseUint(port, 10, 16)
	return err == nil && number > 0
}

const (
	maxSecretFileBytes = 256 << 10
	maxSecretValues    = 1024
)

// ExtractSecretValues collects string values from JSON or assignments in a
// dotenv file. It never expands substitutions or includes file contents in
// errors. Bounding the file and the number of values also bounds the redactor.
func ExtractSecretValues(path string) ([]string, error) {
	return ExtractSecretValuesWithOptions(path, SecretExtractOptions{})
}

// SecretExtractOptions controls optional exclusions of JSON string values.
type SecretExtractOptions struct {
	// ExcludeJSONPaths matches exact root-relative dotted paths. Array indexes
	// are zero-based path components. Dotenv extraction ignores these paths.
	ExcludeJSONPaths []string
}

// ExtractSecretValuesWithOptions collects credentials with explicit exclusions.
func ExtractSecretValuesWithOptions(path string, opts SecretExtractOptions) ([]string, error) {
	file, err := OpenNoFollowRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSecretFileBytes {
		return nil, errors.New("credential file exceeds size limit")
	}
	if !utf8.Valid(data) {
		return nil, errors.New("credential file must be UTF-8")
	}
	values := make(map[string]struct{})
	add := func(value string) error {
		if value != "" {
			values[value] = struct{}{}
		}
		if len(values) > maxSecretValues {
			return errors.New("credential file exceeds value limit")
		}
		return nil
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	if data[0] == '{' || data[0] == '[' || data[0] == '"' || strings.EqualFold(filepath.Ext(path), ".json") {
		err = collectJSONStrings(data, opts.ExcludeJSONPaths, add)
	} else {
		err = collectDotenvValues(string(data), add)
	}
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	slices.Sort(result)
	return result, nil
}

func collectJSONStrings(data []byte, excludedPaths []string, add func(string) error) error {
	const invalid = "invalid JSON credential file"
	excluded := make(map[jsontext.Pointer]bool, len(excludedPaths))
	for _, path := range excludedPaths {
		var pointer jsontext.Pointer
		for part := range strings.SplitSeq(path, ".") {
			pointer = pointer.AppendToken(part)
		}
		excluded[pointer] = true
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(data))
	if kind := decoder.PeekKind(); kind != '{' && kind != '[' && kind != '"' {
		return errors.New(invalid)
	}
	for {
		// Object keys occupy even token indexes within the current object.
		kind, index := decoder.StackIndex(decoder.StackDepth())
		isKey := kind == '{' && index%2 == 0
		token, err := decoder.ReadToken()
		if err != nil {
			return errors.New(invalid)
		}
		if token.Kind() == '"' && !isKey && (len(excluded) == 0 || !excluded[decoder.StackPointer()]) {
			if err := add(token.String()); err != nil {
				return err
			}
		}
		if decoder.StackDepth() == 0 {
			break
		}
	}
	if _, err := decoder.ReadToken(); err != io.EOF {
		return errors.New(invalid)
	}
	return nil
}

func collectDotenvValues(data string, add func(string) error) error {
	return WalkDotEnv(data, func(_, value string) error { return add(value) })
}

// WalkDotEnv parses literal dotenv assignments without expanding variables or
// running shell code. It visits each assignment in source order.
func WalkDotEnv(data string, visit func(name, value string) error) error {
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		name, value, found := strings.Cut(line, "=")
		if !found || !envVarName.MatchString(strings.TrimSpace(name)) {
			return errors.New("invalid dotenv credential assignment")
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "'") || strings.HasPrefix(value, "\"") {
			quoted, err := dotenvQuotedValue(value)
			if err != nil {
				return err
			}
			value = quoted
		} else if comment := inlineDotenvComment.FindStringIndex(value); comment != nil {
			value = value[:comment[0]]
		}
		if err := visit(strings.TrimSpace(name), value); err != nil {
			return err
		}
	}
	return nil
}

func dotenvQuotedValue(value string) (string, error) {
	quote := value[0]
	var parsed strings.Builder
	for i := 1; i < len(value); i++ {
		if value[i] == quote {
			rest := strings.TrimSpace(value[i+1:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				return parsed.String(), nil
			}
			break
		}
		if quote == '"' && value[i] == '\\' && i+1 < len(value) {
			switch value[i+1] {
			case 'n':
				parsed.WriteByte('\n')
			case 'r':
				parsed.WriteByte('\r')
			case 't':
				parsed.WriteByte('\t')
			case '\\', '"':
				parsed.WriteByte(value[i+1])
			default:
				parsed.WriteByte(value[i])
				continue
			}
			i++
			continue
		}
		parsed.WriteByte(value[i])
	}
	return "", errors.New("invalid quoted dotenv credential value")
}

// Snapshot records the types, permissions and contents of explicitly scoped
// paths. Its scope includes absent entries so a later creation is detectable.
type Snapshot struct {
	entries map[string]fingerprint
	exempt  []string
}

type fingerprint struct {
	mode   fs.FileMode
	digest [sha256.Size]byte
	stat   statFingerprint
}

type statFingerprint struct {
	device, inode, links uint64
	size, mtime, ctime   int64
}

type SnapshotDiff struct {
	Unexpected []string
	Exempt     []string
}

const (
	maxSnapshotBytes = 64 << 20
	maxSnapshotDepth = 128
)

// ErrSnapshotLimitExceeded indicates a snapshot could not cover the entire scope.
var ErrSnapshotLimitExceeded = errors.New("snapshot limit exceeded")

// TieredSnapshotOptions bounds tree coverage and content reads. AlwaysHashPaths
// selects absolute paths and descendants whose content is hashed independently
// of the content budget. The entry and depth limits still apply to those paths.
type TieredSnapshotOptions struct {
	MaxEntries          int
	MaxContentBytes     int64
	MaxFileContentBytes int64
	AlwaysHashPaths     []string
}

// TieredSnapshotStats describes the coverage of a successful tiered snapshot.
type TieredSnapshotStats struct {
	TotalEntries       int
	ContentHashedFiles int
	MetadataOnlyFiles  int
}

// SnapshotPathsTiered records SHA-256 and metadata for regular files within
// the supplied content limits and metadata alone for other regular files.
// Directories record their mode and symlinks record metadata and link text.
// A limit or read error invalidates the snapshot. The returned stats on error
// count only the entries recorded before the failure.
func SnapshotPathsTiered(paths, exempt []string, opts TieredSnapshotOptions) (Snapshot, TieredSnapshotStats, error) {
	if opts.MaxContentBytes < 0 || opts.MaxFileContentBytes < 0 {
		return Snapshot{}, TieredSnapshotStats{}, errors.New("snapshot content limits must be nonnegative")
	}
	opts.AlwaysHashPaths = slices.Clone(opts.AlwaysHashPaths)
	for i, path := range opts.AlwaysHashPaths {
		abs, err := snapshotPath(path)
		if err != nil {
			return Snapshot{}, TieredSnapshotStats{}, err
		}
		opts.AlwaysHashPaths[i] = abs
	}
	walker := snapshotWalker{filesLeft: opts.MaxEntries, bytesLeft: opts.MaxContentBytes, tiered: &opts}
	// Walk ancestors before overlapping descendants so each entry is covered once.
	paths = slices.Clone(paths)
	for i, path := range paths {
		paths[i] = filepath.Clean(path)
	}
	slices.Sort(paths)
	snapshot, err := walker.snapshot(paths, exempt)
	return snapshot, walker.stats, err
}

// SnapshotPaths fingerprints only the listed roots and their children.
// Symlinks are recorded by link text. maxFiles bounds all visited entries,
// including directories and missing roots. A limit or read error invalidates
// the entire snapshot.
func SnapshotPaths(paths, exempt []string, maxFiles int) (Snapshot, error) {
	walker := snapshotWalker{filesLeft: maxFiles, bytesLeft: maxSnapshotBytes}
	return walker.snapshot(paths, exempt)
}

func (w *snapshotWalker) snapshot(paths, exempt []string) (Snapshot, error) {
	snapshot := Snapshot{entries: make(map[string]fingerprint)}
	w.entries = snapshot.entries
	for _, path := range exempt {
		abs, err := snapshotPath(path)
		if err != nil {
			return Snapshot{}, err
		}
		snapshot.exempt = append(snapshot.exempt, abs)
	}
	home, _ := os.UserHomeDir()
	for _, path := range paths {
		abs, err := snapshotPath(path)
		if err != nil {
			return Snapshot{}, err
		}
		if filepath.IsAbs(home) && pathContains(abs, filepath.Clean(home), equalPath) {
			return Snapshot{}, errors.New("snapshot cannot cover the home directory")
		}
		if err := w.walkPath(abs); err != nil {
			return Snapshot{}, fmt.Errorf("snapshot %q: %w", abs, err)
		}
	}
	return snapshot, nil
}

func snapshotPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("snapshot paths must be absolute")
	}
	path = filepath.Clean(path)
	if filepath.Dir(path) == path {
		return "", errors.New("snapshot cannot cover a filesystem root")
	}
	return path, nil
}

type snapshotWalker struct {
	entries   map[string]fingerprint
	filesLeft int
	bytesLeft int64
	tiered    *TieredSnapshotOptions
	stats     TieredSnapshotStats
}

func (w *snapshotWalker) walkPath(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return w.add(path, fingerprint{})
	}
	if err != nil {
		return err
	}
	defer root.Close()
	return w.walk(root, filepath.Base(path), path, 0)
}

func (w *snapshotWalker) add(path string, value fingerprint) error {
	if _, exists := w.entries[path]; exists {
		return nil
	}
	if w.filesLeft <= 0 {
		return fmt.Errorf("%w: entry limit", ErrSnapshotLimitExceeded)
	}
	w.filesLeft--
	w.entries[path] = value
	w.stats.TotalEntries++
	return nil
}

func (w *snapshotWalker) walk(parent *os.Root, name, path string, depth int) error {
	if _, exists := w.entries[path]; exists {
		return nil
	}
	if w.filesLeft <= 0 {
		return fmt.Errorf("%w: entry limit at %q", ErrSnapshotLimitExceeded, path)
	}
	if depth > maxSnapshotDepth {
		return fmt.Errorf("%w: depth limit of %d at %q", ErrSnapshotLimitExceeded, maxSnapshotDepth, path)
	}
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) && depth == 0 {
		return w.add(path, fingerprint{})
	}
	if err != nil {
		return err
	}
	entry := fingerprint{mode: info.Mode()}
	switch {
	case info.Mode().IsRegular():
		if w.tiered == nil {
			entry.digest, err = w.hashFile(parent, name, info)
		} else {
			err = w.tierFile(parent, name, path, info, &entry)
		}
	case info.Mode()&fs.ModeSymlink != 0:
		var target string
		target, err = parent.Readlink(name)
		entry.digest = sha256.Sum256([]byte(target))
		if err == nil && w.tiered != nil {
			entry.stat = snapshotStat(info)
			if current, statErr := parent.Lstat(name); statErr != nil || !sameTieredSnapshotFile(info, current) {
				err = fmt.Errorf("symlink %q changed during snapshot", path)
			}
		}
	case info.IsDir():
		if err := w.add(path, entry); err != nil {
			return err
		}
		return w.walkDir(parent, name, path, info, depth)
	default:
		return fmt.Errorf("unsupported file type in snapshot at %q", path)
	}
	if err != nil {
		return err
	}
	return w.add(path, entry)
}

func (w *snapshotWalker) tierFile(parent *os.Root, name, path string, info fs.FileInfo, entry *fingerprint) error {
	// Open even large files so unreadable entries invalidate the snapshot.
	file, err := parent.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !sameTieredSnapshotFile(info, opened) {
		return fmt.Errorf("file %q changed while opening", path)
	}
	entry.stat = snapshotStat(info)
	alwaysHash := slices.ContainsFunc(w.tiered.AlwaysHashPaths, func(prefix string) bool {
		return pathContains(prefix, path, equalSpelling)
	})
	size := info.Size()
	hashContent := alwaysHash || (size <= w.tiered.MaxFileContentBytes && size <= w.bytesLeft)
	if hashContent {
		hash := sha256.New()
		var input io.Reader = file
		if size < math.MaxInt64 {
			input = io.LimitReader(file, size+1)
		}
		read, err := io.Copy(hash, input)
		if err != nil {
			return err
		}
		if after, err := file.Stat(); err != nil || !sameTieredSnapshotFile(info, after) || read != size {
			return fmt.Errorf("file %q changed during snapshot", path)
		}
		copy(entry.digest[:], hash.Sum(nil))
	}
	if current, err := parent.Lstat(name); err != nil || !sameTieredSnapshotFile(info, current) {
		return fmt.Errorf("file %q changed during snapshot", path)
	}
	if hashContent {
		w.stats.ContentHashedFiles++
		if !alwaysHash {
			w.bytesLeft -= size
		}
	} else {
		w.stats.MetadataOnlyFiles++
	}
	return nil
}

func (w *snapshotWalker) hashFile(parent *os.Root, name string, info fs.FileInfo) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	file, err := openRegular(name, parent.Lstat, parent.OpenFile)
	if err != nil {
		return digest, err
	}
	defer file.Close()
	if info.Size() > w.bytesLeft {
		return digest, errors.New("snapshot exceeds byte limit")
	}
	hash := sha256.New()
	read, err := io.Copy(hash, io.LimitReader(file, w.bytesLeft+1))
	if err != nil {
		return digest, err
	}
	if read > w.bytesLeft {
		return digest, errors.New("snapshot exceeds byte limit")
	}
	if after, err := file.Stat(); err != nil || !sameSnapshotFile(info, after) || !singleLinkRegular(after) || read != info.Size() {
		return digest, fmt.Errorf("file %q changed during snapshot", name)
	}
	if current, err := parent.Lstat(name); err != nil || !sameSnapshotFile(info, current) {
		return digest, fmt.Errorf("file %q changed during snapshot", name)
	}
	w.bytesLeft -= read
	copy(digest[:], hash.Sum(nil))
	return digest, nil
}

func (w *snapshotWalker) walkDir(parent *os.Root, name, path string, info fs.FileInfo, depth int) error {
	root, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	same := sameSnapshotFile
	if w.tiered != nil {
		same = sameTieredSnapshotFile
	}
	if opened, err := dir.Stat(); err != nil || !same(info, opened) {
		return fmt.Errorf("directory %q changed during snapshot", path)
	}
	var names []string
	for {
		entries, err := dir.ReadDir(32)
		for _, child := range entries {
			if w.tiered != nil {
				if len(names) == w.filesLeft {
					return fmt.Errorf("%w: entry limit in %q", ErrSnapshotLimitExceeded, path)
				}
				names = append(names, child.Name())
				continue
			}
			if err := w.walk(root, child.Name(), filepath.Join(path, child.Name()), depth+1); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	// A stable order keeps an unchanged tree in the same tiers on each walk.
	slices.Sort(names)
	for _, child := range names {
		if err := w.walk(root, child, filepath.Join(path, child), depth+1); err != nil {
			return err
		}
	}
	if after, err := parent.Lstat(name); err != nil || !same(info, after) {
		return fmt.Errorf("directory %q changed during snapshot", path)
	}
	return nil
}

func sameTieredSnapshotFile(before, after fs.FileInfo) bool {
	return before.Mode() == after.Mode() && snapshotStat(before) == snapshotStat(after)
}

func sameSnapshotFile(before, after fs.FileInfo) bool {
	return os.SameFile(before, after) && before.Mode() == after.Mode() &&
		before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// DiffSnapshots treats a change as exempt only when its path is exempt in both
// snapshots. It reports paths only, without exposing file or symlink contents.
func DiffSnapshots(before, after Snapshot) SnapshotDiff {
	var diff SnapshotDiff
	for path, old := range before.entries {
		if current, exists := after.entries[path]; !exists || old != current {
			diff.add(path, before, after)
		}
	}
	for path := range after.entries {
		if _, exists := before.entries[path]; !exists {
			diff.add(path, before, after)
		}
	}
	slices.Sort(diff.Unexpected)
	slices.Sort(diff.Exempt)
	return diff
}

func (d *SnapshotDiff) add(path string, before, after Snapshot) {
	exempts := func(snapshot Snapshot) bool {
		return slices.ContainsFunc(snapshot.exempt, func(prefix string) bool {
			// Require the declared spelling. Accepting aliases could exempt a
			// different path on a case-sensitive filesystem.
			return pathContains(prefix, path, func(a, b string) bool { return a == b })
		})
	}
	if exempts(before) && exempts(after) {
		d.Exempt = append(d.Exempt, path)
	} else {
		d.Unexpected = append(d.Unexpected, path)
	}
}
