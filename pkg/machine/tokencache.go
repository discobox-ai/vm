package machine

import (
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// SavedToken is an entry of a TokenCache: the token a provider answered for
// a key, when the provider next takes the key, or both. The zero value is an
// entry that holds nothing.
type SavedToken struct {
	// Token is a live credential until Expires. Empty is no token.
	Token   string    `json:"token,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
	// RetryAt is set when the provider refused an exchange for its rate
	// limit: no caller exchanges the key again before it.
	RetryAt time.Time `json:"retryAt,omitzero"`
}

// String says what the entry holds without its token, so one that reaches a
// log or an error message carries nothing that works.
func (s SavedToken) String() string {
	switch {
	case s.Token != "":
		return fmt.Sprintf("token expiring %s", s.Expires.UTC().Format(time.RFC3339))
	case !s.RetryAt.IsZero():
		return fmt.Sprintf("no token until %s", s.RetryAt.UTC().Format(time.RFC3339))
	}
	return "no token"
}

// GoString is String, so %#v leaves the token out too.
func (s SavedToken) GoString() string { return s.String() }

// LogValue is String, so slog leaves the token out too.
func (s SavedToken) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Live reports whether the entry holds a token that has not expired.
func (s SavedToken) Live() bool { return s.Token != "" && time.Now().Before(s.Expires) }

// TokenCache keeps the tokens a driver exchanges its key for (Config.Tokens).
// The driver decides what an entry holds and when it is renewed, and the
// cache decides where it is kept. A cache that cannot use the place it
// keeps entries in keeps them in memory instead, so neither method fails.
//
// An entry's name is 64 lowercase hexadecimal digits: a SHA-256 over the
// driver's name, where it exchanges the key, and the key.
type TokenCache interface {
	// Load returns the entry called name, or the zero SavedToken when there
	// is none.
	Load(name string) SavedToken
	// Update takes the entry's lock, which every process that shares the
	// cache respects, calls change with what the entry holds then, and
	// keeps what change returns. It never waits for the lock: it reports
	// false, and does not call change, while another caller holds it.
	Update(name string, change func(SavedToken) SavedToken) bool
}

// NewMemoryTokens is a TokenCache that lives as long as the process: what a
// driver uses when Config.Tokens is nil.
func NewMemoryTokens() TokenCache {
	return &memoryTokens{entries: map[string]SavedToken{}, updating: map[string]bool{}}
}

type memoryTokens struct {
	mu      sync.Mutex
	entries map[string]SavedToken
	// updating holds the names whose Update is running, which mu is not
	// held for.
	updating map[string]bool
}

func (m *memoryTokens) Load(name string) SavedToken {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[name]
}

func (m *memoryTokens) Update(name string, change func(SavedToken) SavedToken) bool {
	m.mu.Lock()
	if m.updating[name] {
		m.mu.Unlock()
		return false
	}
	m.updating[name] = true
	saved := m.entries[name]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.updating, name)
		// A key that is replaced leaves its entry behind, so each update
		// removes the ones that hold nothing any more.
		for other, s := range m.entries {
			if !s.Live() && !time.Now().Before(s.RetryAt) {
				delete(m.entries, other)
			}
		}
	}()
	saved = change(saved)
	m.mu.Lock()
	m.entries[name] = saved
	m.mu.Unlock()
	return true
}
