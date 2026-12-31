package tokenfile

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A volume that ignores ownership is refused: every user opens its files as
// their owner.
func TestAVolumeThatIgnoresOwnershipIsRefused(t *testing.T) {
	image, volume := filepath.Join(t.TempDir(), "disk.dmg"), t.TempDir()
	hdiutil := func(args ...string) {
		t.Helper()
		// It is at times refused for a moment, "Resource busy".
		for try := 1; ; try++ {
			out, err := exec.CommandContext(t.Context(), "/usr/bin/hdiutil", args...).CombinedOutput()
			if err == nil {
				return
			}
			if try == 5 {
				t.Fatalf("hdiutil %s: %v: %s", args[0], err, out)
			}
			time.Sleep(time.Second)
		}
	}
	hdiutil("create", "-size", "10m", "-fs", "HFS+", "-volname", "tokenfile", image)
	hdiutil("attach", "-owners", "off", "-nobrowse", "-mountpoint", volume, image)
	t.Cleanup(func() {
		if out, err := exec.Command("/usr/bin/hdiutil", "detach", "-force", volume).CombinedOutput(); err != nil { //nolint:noctx // the test's context has ended
			t.Errorf("detach: %v: %s", err, out)
		}
	})
	if why := refuses(t, filepath.Join(volume, "tokens")); !strings.Contains(why, "ignores ownership") {
		t.Errorf("refused for another reason: %s", why)
	}
}

// An access list is refused, whether the directory inherits it from the root
// or a file has one of its own: macOS grants what it allows whatever the mode.
func TestAnAccessListIsRefused(t *testing.T) {
	chmod := func(t *testing.T, acl, path string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", acl, path).CombinedOutput(); err != nil {
			t.Fatalf("chmod +a: %v: %s", err, out)
		}
	}
	t.Run("inherited", func(t *testing.T) {
		root := openRoot(t)
		chmod(t, "everyone allow read,write,execute,file_inherit,directory_inherit", root)
		if why := refuses(t, filepath.Join(root, "tokens")); !strings.Contains(why, "access list") {
			t.Errorf("refused for another reason: %s", why)
		}
	})
	t.Run("a file's own", func(t *testing.T) {
		dir := filepath.Join(openRoot(t), "tokens")
		open(t, dir).Update(entryA, put(live()))
		chmod(t, "everyone allow read", filepath.Join(dir, entryA+entrySuffix))
		if why := refuses(t, dir); !strings.Contains(why, "access list") {
			t.Errorf("refused for another reason: %s", why)
		}
	})
}
