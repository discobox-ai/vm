package tokenfile

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

const secret = "the-live-token"

var (
	entryA = strings.Repeat("a", nameLen)
	entryB = strings.Repeat("b", nameLen)
)

func put(saved machine.SavedToken) func(machine.SavedToken) machine.SavedToken {
	return func(machine.SavedToken) machine.SavedToken { return saved }
}

func live() machine.SavedToken {
	return machine.SavedToken{Token: secret, Expires: time.Now().Add(time.Hour).Truncate(time.Second)}
}

// open is a Cache in dir that must not fail.
func open(t *testing.T, dir string) *Cache {
	t.Helper()
	return New(dir, func(err error) { t.Errorf("the cache failed: %v", err) })
}

// refuses checks that a Cache in dir warns once, with no token in the
// warning, never answers what is there, writes no token, and works from
// memory. It returns the warning.
func refuses(t *testing.T, dir string) string {
	t.Helper()
	var warnings []string
	c := New(dir, func(err error) { warnings = append(warnings, err.Error()) })
	if got := c.Load(entryA); got.Token != "" {
		t.Error("a token that another user could have written or read was used")
	}
	mine := live()
	mine.Token = "mine"
	if !c.Update(entryA, put(mine)) || c.Load(entryA).Token != "mine" {
		t.Error("the memory it falls back to does not keep an entry")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], dir) || strings.Contains(warnings[0], secret) || strings.Contains(warnings[0], "mine") {
		t.Errorf("warnings %q, want one that names %s and no token", warnings, dir)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		if info, err := os.Stat(f); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if data, err := os.ReadFile(f); err == nil && strings.Contains(string(data), "mine") {
			t.Errorf("%s has the token", f)
		}
	}
	return strings.Join(warnings, "")
}

func names(t *testing.T, dir string) string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".lock") {
			out = append(out, f.Name())
		}
	}
	return strings.Join(out, " ")
}

// What one process saves the next one reads, and nothing is made until it is
// asked for.
func TestAnEntryOutlivesItsProcess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "root", "cache", "cli", "tokens")
	first := open(t, dir)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("New made the directory: %v", err)
	}
	if got := first.Load(entryA); got != (machine.SavedToken{}) {
		t.Fatalf("an empty cache has %v", got)
	}
	want := live()
	if !first.Update(entryA, put(want)) {
		t.Fatal("the lock of a new entry is held")
	}
	got := open(t, dir).Load(entryA)
	if got.Token != want.Token || !got.Expires.Equal(want.Expires) {
		t.Fatalf("read %v, want %v", got, want)
	}
	if left := open(t, dir).Load(entryB); left.Token != "" {
		t.Fatal("another key's entry has the token")
	}
}

// A write removes the entries that have expired, of every key, and what a
// process that died left, but no entry with a token or a retry time to come.
func TestAWriteRemovesWhatIsSpent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tokens")
	c := open(t, dir)
	soon := machine.SavedToken{Token: secret, Expires: time.Now().Add(300 * time.Millisecond)}
	waiting := strings.Repeat("c", nameLen)
	c.Update(entryA, put(soon))
	c.Update(waiting, put(machine.SavedToken{RetryAt: time.Now().Add(time.Minute)}))
	f, err := createOwned(filepath.Join(dir, entryA+tempInfix+"dead"))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	time.Sleep(400 * time.Millisecond)
	c.Update(entryB, put(live()))
	if got, want := names(t, dir), entryB+".json "+waiting+".json"; got != want {
		t.Fatalf("left %s, want %s", got, want)
	}
	c.Update(entryB, put(machine.SavedToken{}))
	if got, want := names(t, dir), waiting+".json"; got != want {
		t.Fatalf("left %s, want %s", got, want)
	}
}

// A file cut short is an empty entry, which the next write replaces.
func TestAFileThatIsNoEntryIsReplaced(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tokens")
	c := open(t, dir)
	c.Load(entryA)
	f, err := createOwned(c.path(entryA))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"token":"tr`)
	_ = f.Close()
	if got := c.Load(entryA); got.Token != "" {
		t.Fatalf("read %v from half a file", got)
	}
	c.Update(entryA, put(live()))
	if c.Load(entryA).Token != secret {
		t.Fatal("the file was not replaced")
	}
}

// A path that cannot be a directory is refused.
func TestAFileInTheDirectorysPlace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	refuses(t, dir)
}

// holderEnv makes the test binary hold the lock of entryA in the directory it
// names, say so, and wait to be killed.
const holderEnv = "TOKENFILE_TEST_HOLD"

func TestMain(m *testing.M) {
	if dir := os.Getenv(holderEnv); dir != "" {
		New(dir, func(err error) { panic(err) }).Update(entryA, func(s machine.SavedToken) machine.SavedToken {
			_, _ = os.Stdout.WriteString("held\n")
			time.Sleep(time.Hour)
			return s
		})
	}
	os.Exit(m.Run())
}

// Update does not wait for a lock another process holds, and gets it once
// that process is killed.
func TestALockOfAnotherProcess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tokens")
	c := open(t, dir)
	holder := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$") //nolint:gosec // G204: this test binary
	holder.Env = append(os.Environ(), holderEnv+"="+dir)
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("the holder said %q: %v", line, err)
	}
	if c.Update(entryA, put(live())) {
		t.Fatal("two processes hold one lock")
	}
	if !c.Update(entryB, put(live())) {
		t.Fatal("another key's lock is held too")
	}
	_ = holder.Process.Kill()
	_ = holder.Wait()
	for deadline := time.Now().Add(10 * time.Second); !c.Update(entryA, put(live())); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a killed process still holds its lock")
		}
	}
}

// Processes that read and replace one entry at once never fail, nor read half
// a file.
func TestReadersAndWritersAtOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tokens")
	open(t, dir).Update(entryA, put(live()))
	var wg sync.WaitGroup
	for range 8 {
		c := open(t, dir)
		wg.Go(func() {
			for range 25 {
				if c.Load(entryA).Token != secret {
					t.Error("the entry was read without its token")
				}
				c.Update(entryA, func(s machine.SavedToken) machine.SavedToken {
					s.Expires = s.Expires.Add(time.Second)
					return s
				})
			}
		})
	}
	wg.Wait()
}
