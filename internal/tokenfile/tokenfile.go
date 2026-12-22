// Package tokenfile keeps the tokens a driver exchanges its key for in files
// that only this user can open, so that one disco-vm command uses the token
// the one before it got (ADR 26-12-21-618 §3).
package tokenfile

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	entrySuffix = ".json"
	// tempInfix is in the name of a file an entry is written to before it
	// is renamed into place. One that its entry's lock does not cover any
	// more was left by a process that died.
	tempInfix = ".tmp-"
	// maxEntry is the most of an entry's file that is read.
	maxEntry = 64 << 10
)

// Cache is a machine.TokenCache of files in one directory. The first time
// the directory or a file in it cannot be used, or could be opened by another
// user, Cache warns and keeps every entry in memory from then on.
type Cache struct {
	dir  string
	warn func(error)
	// memory is what the Cache uses once it has failed.
	memory machine.TokenCache

	mu     sync.Mutex
	ready  bool
	failed bool
}

// New is a Cache in dir, which nothing makes or reads until a driver asks for
// an entry. warn is called at most once, with why the Cache stopped using dir.
func New(dir string, warn func(error)) *Cache {
	return &Cache{dir: dir, warn: warn, memory: machine.NewMemoryTokens()}
}

// Load returns the entry called name.
func (c *Cache) Load(name string) machine.SavedToken {
	if !c.usable(name) {
		return c.memory.Load(name)
	}
	saved, err := c.read(name)
	if err != nil {
		c.fail(err)
		return c.memory.Load(name)
	}
	return saved
}

// Update changes the entry called name under a lock that the operating system
// releases if this process dies.
func (c *Cache) Update(name string, change func(machine.SavedToken) machine.SavedToken) bool {
	if !c.usable(name) {
		return c.memory.Update(name, change)
	}
	lock, err := c.lock(name)
	if errors.Is(err, fsutil.ErrLocked) {
		return false
	}
	if err != nil {
		c.fail(err)
		return c.memory.Update(name, change)
	}
	defer lock.Close()
	saved, err := c.read(name)
	if err != nil {
		c.fail(err)
		return c.memory.Update(name, change)
	}
	next := change(saved)
	if next == saved {
		return true
	}
	if err := c.write(name, next); err != nil {
		c.fail(err)
		return c.memory.Update(name, func(machine.SavedToken) machine.SavedToken { return next })
	}
	c.sweep(name)
	return true
}

// usable reports whether the files may be used, making the directory, or
// checking the one there is, on the first call.
func (c *Cache) usable(name string) bool {
	c.mu.Lock()
	ready, failed := c.ready, c.failed
	c.mu.Unlock()
	if failed {
		return false
	}
	if !validName(name) {
		c.fail(fmt.Errorf("an entry's name is not %d hexadecimal digits", nameLen))
		return false
	}
	if ready {
		return true
	}
	if err := os.MkdirAll(filepath.Dir(c.dir), 0o755); err != nil {
		c.fail(err)
		return false
	}
	if err := secureDir(c.dir); err != nil {
		c.fail(err)
		return false
	}
	c.mu.Lock()
	c.ready = true
	c.mu.Unlock()
	return true
}

func (c *Cache) fail(err error) {
	c.mu.Lock()
	first := !c.failed
	c.failed = true
	c.mu.Unlock()
	if first {
		c.warn(fmt.Errorf("%s: %w", c.dir, err))
	}
}

const nameLen = 64

func validName(name string) bool {
	_, err := hex.DecodeString(name)
	return err == nil && len(name) == nameLen && strings.ToLower(name) == name
}

func (c *Cache) path(name string) string { return filepath.Join(c.dir, name+entrySuffix) }

// read is the entry in name's file. No file is an entry that holds nothing,
// and so is one that is not an entry, such as one a full disk cut short,
// which the next write replaces.
func (c *Cache) read(name string) (machine.SavedToken, error) {
	f, err := openOwned(c.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return machine.SavedToken{}, nil
	}
	if err != nil {
		return machine.SavedToken{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEntry))
	if err != nil {
		return machine.SavedToken{}, err
	}
	var saved machine.SavedToken
	if json.Unmarshal(data, &saved) != nil {
		return machine.SavedToken{}, nil
	}
	return saved, nil
}

// write puts saved in name's file, whose lock the caller holds. The file it
// writes the token to is new, and is checked while it is still empty.
func (c *Cache) write(name string, saved machine.SavedToken) error {
	if spent(saved) {
		err := os.Remove(c.path(name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	temp := filepath.Join(c.dir, name+tempInfix+fsutil.RandomHex(8))
	f, err := createOwned(temp)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err == nil {
		err = replace(temp, c.path(name))
	}
	if err != nil {
		_ = os.Remove(temp)
	}
	return err
}

// spent reports whether an entry holds nothing any more.
func spent(saved machine.SavedToken) bool {
	return !saved.Live() && !time.Now().Before(saved.RetryAt)
}

// lockPath is the file whose lock covers name's entry. There are 16 for all
// entries, by the name's first digit, so lock files, which cannot be removed
// safely, do not pile up as keys are replaced. Two keys that share one wait
// for each other's exchange.
func (c *Cache) lockPath(name string) string { return filepath.Join(c.dir, name[:1]+".lock") }

// lock takes the lock of name's entry until the file is closed, or fails with
// fsutil.ErrLocked.
func (c *Cache) lock(name string) (*os.File, error) {
	path := c.lockPath(name)
	f, err := openOwned(path)
	if errors.Is(err, fs.ErrNotExist) {
		if f, err = createOwned(path); errors.Is(err, fs.ErrExist) {
			// Another process made it first.
			f, err = openOwned(path)
		}
	}
	if err != nil {
		return nil, err
	}
	held, err := fsutil.TryLockFile(f)
	if err == nil && !held {
		err = fsutil.ErrLocked
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}

// sweep removes the entries that hold nothing any more, and what processes
// that died left half written. The caller holds the lock of the entry called
// held. An entry whose lock is taken, and one that cannot be read, is left
// for a later write.
func (c *Cache) sweep(held string) {
	files, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	for _, file := range files {
		if len(file.Name()) <= nameLen {
			continue
		}
		name, rest := file.Name()[:nameLen], file.Name()[nameLen:]
		if !validName(name) || rest != entrySuffix && !strings.HasPrefix(rest, tempInfix) {
			continue
		}
		c.sweepFile(name, file.Name(), held)
	}
}

func (c *Cache) sweepFile(name, file, held string) {
	if c.lockPath(name) != c.lockPath(held) {
		lock, err := c.lock(name)
		if err != nil {
			return
		}
		defer lock.Close()
	}
	if strings.HasSuffix(file, entrySuffix) {
		if saved, err := c.read(name); err != nil || !spent(saved) {
			return
		}
	}
	_ = os.Remove(filepath.Join(c.dir, file))
}
