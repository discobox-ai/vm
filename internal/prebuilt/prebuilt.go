// Package prebuilt is how CI reuses the krun kernel and the libkrun runtime
// across runs (ADR 26-12-15-101): each is keyed by a hash of its build
// context, its build arguments, and its platforms; main publishes each key
// once, as an image in one GHCR package; and a run that may pull takes the
// image of its key, or builds from source when there is none.
//
// The build arguments are a bake target, the JSON object the Taskfile keeps
// in one variable and passes to docker buildx bake. The key reads that same
// text, so an argument added to the build is in the key with no second edit.
package prebuilt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
)

// Repository is the package every prebuilt is a tag of.
const Repository = "ghcr.io/discobox-ai/disco-vm-ci"

// keyFormat is the version of the text a key hashes. It changes whenever
// that text's layout changes, so a new format never matches an old tag, and
// bumping it rebuilds every prebuilt (ADR 26-12-15-101 §3). Format 2 added
// a line for each named context (ADR 26-12-18-293).
const keyFormat = 2

var artifactPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Artifact is one prebuilt: its name, the directory a build writes it to,
// and its bake target.
type Artifact struct {
	Name string
	Dir  string
	// Target is the bake target's JSON, exactly as the Taskfile passes it.
	Target string
}

// target is what the key reads from a bake target; the rest of it is in the
// key as text.
type target struct {
	Context string `json:"context"`
	// Contexts are the named contexts, each a directory the build reads
	// beside its context (a bind mount's from=), so each is an input the key
	// hashes.
	Contexts  map[string]string `json:"contexts"`
	Platforms []string          `json:"platforms"`
}

// Check refuses an artifact whose name is not a tag's word, or whose target
// does not name one context and one platform.
func (a Artifact) Check() error {
	if !artifactPattern.MatchString(a.Name) {
		return fmt.Errorf("%q is not an artifact name", a.Name)
	}
	if a.Dir == "" {
		return fmt.Errorf("%s: no directory", a.Name)
	}
	_, err := a.target()
	return err
}

func (a Artifact) target() (target, error) {
	var t target
	dec := json.NewDecoder(strings.NewReader(a.Target))
	if err := dec.Decode(&t); err != nil {
		return t, fmt.Errorf("%s: the bake target is not JSON: %w", a.Name, err)
	}
	if t.Context == "" {
		return t, fmt.Errorf("%s: the bake target names no context", a.Name)
	}
	if len(t.Platforms) != 1 {
		return t, fmt.Errorf("%s: the bake target names %d platforms, not one", a.Name, len(t.Platforms))
	}
	for name, dir := range t.Contexts {
		// A context buildx resolves itself (another target, an image, a URL)
		// is not a directory the key can hash.
		if dir == "" || strings.HasPrefix(dir, "target:") || strings.Contains(dir, "://") {
			return t, fmt.Errorf("%s: named context %s is %q, not a directory", a.Name, name, dir)
		}
	}
	return t, nil
}

// BuildPlatform is the platform a build on this host runs on.
func BuildPlatform() string {
	return "linux/" + runtime.GOARCH
}

// KeyText is the text a key hashes: the artifact and the key format, a hash
// of every file in the build context, the same of each named context's, by
// name, the target and build platforms, and the bake target as the Taskfile
// passes it.
func (a Artifact) KeyText(buildPlatform string) (string, error) {
	t, err := a.target()
	if err != nil {
		return "", err
	}
	files, err := HashFiles(t.Context)
	if err != nil {
		return "", fmt.Errorf("%s: %w", a.Name, err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %d\nfiles %s\n", a.Name, keyFormat, files)
	for _, name := range slices.Sorted(maps.Keys(t.Contexts)) {
		named, err := HashFiles(t.Contexts[name])
		if err != nil {
			return "", fmt.Errorf("%s: named context %s: %w", a.Name, name, err)
		}
		fmt.Fprintf(&b, "context %s %s\n", name, named)
	}
	fmt.Fprintf(&b, "platform %s build %s\nargs %s\n", t.Platforms[0], buildPlatform, a.Target)
	return b.String(), nil
}

// Key is the SHA-256 of KeyText, in hex.
func (a Artifact) Key(buildPlatform string) (string, error) {
	text, err := a.KeyText(buildPlatform)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:]), nil
}

// Tag is the artifact's tag in Repository for key.
func (a Artifact) Tag(key string) string {
	return a.Name + "-" + key
}

// HashFiles hashes every file under dir, as buildx sends the directory,
// tracked by git or not: each regular file's path, whether it is
// executable, and its content, and each symbolic link's path and target,
// in path order. Only the executable bit of a mode is read, as git keeps
// it, so a checkout's umask does not change a key.
func HashFiles(dir string) (string, error) {
	type entry struct{ path, line string }
	var entries []entry
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			to, err := os.Readlink(path)
			if err != nil {
				return err
			}
			entries = append(entries, entry{rel, fmt.Sprintf("%q link %q", rel, to)})
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			exec := "-"
			if info.Mode().Perm()&0o111 != 0 {
				exec = "x"
			}
			sum, err := hashFile(path)
			if err != nil {
				return err
			}
			entries = append(entries, entry{rel, fmt.Sprintf("%q %s %s", rel, exec, sum)})
		default:
			return fmt.Errorf("%s is not a regular file, a directory, or a link", path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", fmt.Errorf("%s holds no files", dir)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].path < entries[j].path })
	h := sha256.New()
	for _, e := range entries {
		fmt.Fprintln(h, e.line)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a file of the build context
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// RecordName is the file in an artifact's directory that says which key
// it holds and how it came. Nothing reads the directory's other files
// without it.
const RecordName = ".prebuilt.json"

// How an artifact's directory was filled.
const (
	HowPulled = "pulled"
	HowBuilt  = "built"
)

// Record is what RecordName holds.
type Record struct {
	Artifact string `json:"artifact"`
	Key      string `json:"key"`
	How      string `json:"how"`
	// Digest is the image's, when pulled.
	Digest string `json:"digest,omitempty"`
}

// Empty removes dir and what it holds, and makes it again, empty: buildx's
// local output does not clear its directory, so a file of an older key
// would stay beside a new build.
func Empty(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

// WriteRecord records in dir the key it holds and how it came, last, once
// its files are written.
func WriteRecord(dir string, r Record) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, RecordName), append(data, '\n'), 0o644) //nolint:gosec // G306: a build output, as readable as the rest
}

// ErrNoRecord is a directory with no record: emptied and not yet filled.
var ErrNoRecord = errors.New("no record")

// ReadRecord reads dir's record.
func ReadRecord(dir string) (Record, error) {
	var r Record
	data, err := os.ReadFile(filepath.Join(dir, RecordName)) //nolint:gosec // G304: the artifact's own directory
	if errors.Is(err, fs.ErrNotExist) {
		return r, fmt.Errorf("%s: %w", dir, ErrNoRecord)
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("%s: %w", filepath.Join(dir, RecordName), err)
	}
	return r, nil
}

// CheckCurrent refuses a directory whose record is not the artifact's
// current key, so a kernel or runtime of an older key is never booted as if
// it were tested.
func CheckCurrent(a Artifact, key string) (Record, error) {
	r, err := ReadRecord(a.Dir)
	if err != nil {
		return r, fmt.Errorf("%s: %w", a.Name, err)
	}
	if r.Artifact != a.Name || r.Key != key {
		return r, fmt.Errorf("%s: %s holds %s of key %s, not the current key %s", a.Name, a.Dir, r.Artifact, r.Key, key)
	}
	return r, nil
}
