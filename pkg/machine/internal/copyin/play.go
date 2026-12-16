package copyin

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

// Play answers argv if it runs one of the copy scripts
// (execcopy.CopyScript of CopyInScript, CopyOutScript, or a staged copy's
// CopyStageScript, CopyPartScript, CopyUnpackScript or CopyCleanScript),
// as the script would in a guest whose root is the host directory root:
// every guest path is resolved under it. It returns the script's exit code
// and true, or false for any other argv.
func Play(root string, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
	if len(argv) < 4 || argv[0] != "sh" || argv[1] != "-c" {
		return 0, false
	}
	args := argv[4:]
	at := func(p string) string { return guest.Resolve(root, p) }
	fail := func(code int, err error) (int, bool) {
		_, _ = io.WriteString(stderr, err.Error())
		return code, true
	}
	switch argv[2] {
	case execcopy.CopyInScript:
		if len(args) != 1 {
			return fail(2, errors.New("no directory"))
		}
		if err := Unpack(stdin, at(args[0])); err != nil {
			return fail(2, err)
		}
		return 0, true
	case execcopy.CopyOutScript:
		if len(args) != 1 {
			return fail(2, errors.New("no path"))
		}
		return Out(at(args[0]), stdin, stdout, stderr), true
	case execcopy.CopyStageScript:
		stage, err := makeStage(at("/var/tmp"))
		if err != nil {
			return fail(1, err)
		}
		_, _ = fmt.Fprintln(stdout, path.Join("/var/tmp", stage))
		return 0, true
	case execcopy.CopyPartScript:
		if len(args) != 2 {
			return fail(2, errors.New("no stage and part"))
		}
		sum, err := writePart(filepath.Join(at(args[0]), args[1]), stdin)
		if err != nil {
			return fail(1, err)
		}
		_, _ = fmt.Fprintf(stdout, "%s  -\n", sum)
		return 0, true
	case execcopy.CopyUnpackScript:
		if len(args) < 2 {
			return fail(2, errors.New("no stage and directory"))
		}
		return unpackStage(at(args[0]), at(args[1]), args[2:], stderr), true
	case execcopy.CopyCleanScript:
		if len(args) < 1 {
			return fail(2, errors.New("no stage"))
		}
		s := at(args[0])
		if os.Rename(s, s+".clean") == nil {
			_ = os.RemoveAll(s + ".clean")
		}
		if len(args) > 1 && args[1] == "unpack" {
			_ = os.RemoveAll(s + ".unpack")
		}
		return 0, true
	}
	return 0, false
}

// makeStage does what CopyStageScript does in dir, the guest's /var/tmp:
// it removes stages a day old and makes a new one, returning its name.
func makeStage(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o1777); err != nil { //nolint:gosec // G301: /var/tmp's own mode
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(dir, "disco-vm-copy.*"))
	for _, o := range old {
		if fi, err := os.Stat(o); err == nil && fi.IsDir() && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(o)
		}
	}
	stage, err := os.MkdirTemp(dir, "disco-vm-copy.")
	if err != nil {
		return "", err
	}
	return filepath.Base(stage), nil
}

// writePart does what CopyPartScript does: it writes stdin to the new file
// name, never one that is there, and returns the SHA-256 of what it holds.
func writePart(name string, stdin io.Reader) (string, error) {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a fake guest's own stage
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, stdin); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	b, err := os.ReadFile(name) //nolint:gosec // G304: a fake guest's own stage
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// unpackStage does what CopyUnpackScript does: it claims the stage, checks
// every part is in it, unpacks them in order into dir as CopyInScript
// does, and removes the claimed stage whatever the outcome.
func unpackStage(stage, dir string, parts []string, stderr io.Writer) int {
	claimed := stage + ".unpack"
	if err := os.Rename(stage, claimed); err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return execcopy.CopyStageClaimed
	}
	defer func() { _ = os.RemoveAll(claimed) }()
	var readers []io.Reader
	for _, p := range parts {
		if strings.Contains(p, "/") {
			_, _ = fmt.Fprintf(stderr, "%s: not in the stage", p)
			return 1
		}
		f, err := os.Open(filepath.Join(claimed, p)) //nolint:gosec // G304: a fake guest's own stage
		if errors.Is(err, fs.ErrNotExist) {
			_, _ = fmt.Fprintf(stderr, "%s: not in the stage", p)
			return 1
		}
		if err != nil {
			_, _ = io.WriteString(stderr, err.Error())
			return 1
		}
		defer func() { _ = f.Close() }()
		readers = append(readers, f)
	}
	if err := Unpack(io.MultiReader(readers...), dir); err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 2
	}
	return 0
}
