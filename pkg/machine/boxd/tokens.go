package boxd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// tokenMargin is how long before its expiry a token is renewed.
	tokenMargin = 5 * time.Minute
	// exchangeLimit bounds one exchange, which holds the entry's lock.
	exchangeLimit = 30 * time.Second
	// retryMost is the longest a 429 keeps a key from being exchanged:
	// boxd's window, and what a 429 with no Retry-After is taken to mean.
	// retryLeast keeps a Retry-After of 0 from being a loop.
	retryMost  = time.Minute
	retryLeast = time.Second
	// entryEvery is how often a call asks again for an entry's lock that
	// another holds.
	entryEvery = 50 * time.Millisecond
)

// tokenWait bounds what one call waits for a token in all: one of boxd's
// windows of a minute, and one more exchange (ADR 26-12-21-618 §7).
var tokenWait = 90 * time.Second

// errRateLimited is a 429 from the exchange. It is never returned by itself.
var errRateLimited = errors.New("boxd limits the exchanges from one address")

// tokens exchanges an API key for the token boxd takes on a call, keeps it
// in cache, and renews it, one exchange at a time for a key among everything
// that shares the cache (ADR 26-12-21-618 §§4-7).
type tokens struct {
	url   string
	http  *http.Client
	cache machine.TokenCache

	mu sync.Mutex
	// held is the last entry seen, of the key whose entry is heldName, so a
	// call with a good token reads no file.
	held     machine.SavedToken
	heldName string
	// exchanged is the last token this process exchanged a key for itself,
	// and refused the last one boxd refused, which is never used again even
	// where the cache still has it.
	exchanged string
	refused   string
}

func newTokens(url string, client *http.Client, cache machine.TokenCache) *tokens {
	if cache == nil {
		cache = machine.NewMemoryTokens()
	}
	return &tokens{url: url, http: client, cache: cache}
}

// entry names the cache entry of key: another key, or another cluster's
// exchange, has another.
func (t *tokens) entry(key string) string {
	sum := sha256.Sum256([]byte("boxd\x00" + t.url + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

// get is a token for key: the one held or saved while it has more than
// tokenMargin left, else a new one. While a new one cannot be had for now, a
// token that has not expired is used, without waiting. With none, get waits
// for the key's retry time, the lock, and the exchange, for at most wait in
// all and no longer than ctx.
func (t *tokens) get(ctx context.Context, key string, wait time.Duration) (credential, error) {
	name := t.entry(key)
	if held := t.see(name, machine.SavedToken{}); fresh(held) {
		return t.credential(name, held), nil
	}
	limited, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var refusal error
	for {
		saved := t.see(name, t.cache.Load(name))
		if fresh(saved) {
			return t.credential(name, saved), nil
		}
		if retry := retryIn(saved); retry > 0 {
			if saved.Live() {
				return t.credential(name, saved), nil
			}
			err := refusal
			if err == nil {
				// Another caller was answered the 429.
				err = fmt.Errorf("boxd: exchange API key: 429 Too Many Requests: %w, and takes the next in %s", errRateLimited, retry.Round(time.Second))
			}
			if deadline, _ := limited.Deadline(); time.Now().Add(retry).After(deadline) {
				return credential{}, err
			}
			if ended := sleep(limited, retry); ended != nil {
				return credential{}, fmt.Errorf("%w: %w", err, ended)
			}
			refusal = nil
			continue
		}
		var next machine.SavedToken
		var err error
		asked := false
		ran := t.cache.Update(name, func(now machine.SavedToken) machine.SavedToken {
			now = t.unrefused(now)
			if fresh(now) || retryIn(now) > 0 {
				// Another caller exchanged the key since saved was read.
				return now
			}
			asked = true
			next, err = t.exchange(limited, key)
			if err == nil {
				return next
			}
			now.RetryAt = next.RetryAt
			return now
		})
		switch {
		case !ran && saved.Live():
			return t.credential(name, saved), nil
		case !ran:
			if err := sleep(limited, entryEvery); err != nil {
				return credential{}, fmt.Errorf("boxd: exchange API key: another call or process is exchanging the key, and did not finish in time: %w", err)
			}
		case !asked:
			// The entry has what the other caller got.
		case err == nil:
			t.mu.Lock()
			t.held, t.heldName, t.exchanged = next, name, next.Token
			t.mu.Unlock()
			return credential{bearer: next.Token, entry: name}, nil
		case errors.Is(err, errRateLimited):
			refusal = err
			t.see(name, next)
		case errors.Is(err, machine.ErrUnavailable) && saved.Live():
			return t.credential(name, saved), nil
		default:
			return credential{}, err
		}
	}
}

func (t *tokens) credential(name string, saved machine.SavedToken) credential {
	t.mu.Lock()
	defer t.mu.Unlock()
	return credential{bearer: saved.Token, entry: name, saved: saved.Token != t.exchanged}
}

// see is what is known of the entry called name once loaded has been read
// from it: the token that lives longer, of the one held and loaded's, and the
// later retry time that still counts. It is held from then on.
func (t *tokens) see(name string, loaded machine.SavedToken) machine.SavedToken {
	t.mu.Lock()
	defer t.mu.Unlock()
	loaded = t.withoutRefused(loaded)
	if t.heldName != name {
		t.held, t.heldName = machine.SavedToken{}, name
	}
	if loaded.Token != "" && loaded.Expires.After(t.held.Expires) {
		t.held.Token, t.held.Expires = loaded.Token, loaded.Expires
	}
	if retryIn(loaded) > retryIn(t.held) {
		t.held.RetryAt = loaded.RetryAt
	}
	return t.held
}

// unrefused is saved without its token where boxd has refused that token.
func (t *tokens) unrefused(saved machine.SavedToken) machine.SavedToken {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.withoutRefused(saved)
}

// withoutRefused is unrefused for a caller that holds mu.
func (t *tokens) withoutRefused(saved machine.SavedToken) machine.SavedToken {
	if saved.Token != "" && saved.Token == t.refused {
		saved.Token, saved.Expires = "", time.Time{}
	}
	return saved
}

// drop forgets a token boxd refused, here and in the cache, where only an
// entry that still has it changes. An entry whose lock another caller holds
// is left: that caller is renewing it, and this process does not use the
// token again either way.
func (t *tokens) drop(cred credential) {
	t.mu.Lock()
	t.refused = cred.bearer
	if t.held.Token == cred.bearer {
		t.held.Token, t.held.Expires = "", time.Time{}
	}
	t.mu.Unlock()
	t.cache.Update(cred.entry, t.unrefused)
}

// fresh reports whether saved has a token that needs no renewal yet.
func fresh(saved machine.SavedToken) bool {
	return saved.Token != "" && time.Until(saved.Expires) > tokenMargin
}

// retryIn is how long until the key may be exchanged again, and 0 for now. A
// time further ahead than any 429 sets, as after the clock was set back, is
// none.
func retryIn(saved machine.SavedToken) time.Duration {
	in := time.Until(saved.RetryAt)
	if in < 0 || in > retryMost {
		return 0
	}
	return in
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// exchange asks boxd for a token for key, once. Refused for boxd's rate
// limit, it fails with errRateLimited and returns when to ask again.
func (t *tokens) exchange(ctx context.Context, key string) (machine.SavedToken, error) {
	ctx, cancel := context.WithTimeout(ctx, exchangeLimit)
	defer cancel()
	body, err := json.Marshal(map[string]string{"api_key": key})
	if err != nil {
		return machine.SavedToken{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return machine.SavedToken{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	started := time.Now()
	resp, err := t.http.Do(req)
	machine.DebugCall(started, err, "boxd POST %s", t.url)
	if err != nil {
		return machine.SavedToken{}, fmt.Errorf("boxd: exchange API key: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err := fmt.Errorf("boxd: exchange API key: %s: %s", resp.Status, bytes.TrimSpace(msg))
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			err = fmt.Errorf("%w: %w", err, machine.ErrUnauthorized)
		case http.StatusTooManyRequests:
			// boxd's own answer, not an outage: never ErrUnavailable.
			return machine.SavedToken{RetryAt: time.Now().Add(retryAfter(resp.Header))}, fmt.Errorf("%w: %w", err, errRateLimited)
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			// boxd's console, or its gateway, cannot serve the exchange for
			// now (it answers 504 while it cannot reach the home region). A
			// 500 is boxd answering, and stays its own error.
			err = fmt.Errorf("%w: %w", err, machine.ErrUnavailable)
		}
		return machine.SavedToken{}, err
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return machine.SavedToken{}, fmt.Errorf("boxd: exchange API key: %w", err)
	}
	if out.Token == "" {
		return machine.SavedToken{}, errors.New("boxd: exchange API key: no token in the answer")
	}
	return machine.SavedToken{Token: out.Token, Expires: time.Unix(out.ExpiresAt, 0)}, nil
}

// retryAfter is how long a 429 asks to be left alone: its Retry-After, in
// seconds or as a date, between retryLeast and retryMost, and retryMost
// without one.
func retryAfter(h http.Header) time.Duration {
	after := retryMost
	value := strings.TrimSpace(h.Get("Retry-After"))
	if secs, err := strconv.ParseInt(value, 10, 32); err == nil {
		after = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		after = time.Until(at)
	}
	return min(max(after, retryLeast), retryMost)
}
