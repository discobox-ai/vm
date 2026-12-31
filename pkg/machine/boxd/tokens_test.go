package boxd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
)

// exchanger is a token exchange with no network, so it runs on synctest's
// clock. Each token it answers is numbered and lives an hour.
type exchanger struct {
	calls atomic.Int64
	// answer is the status of the nth exchange, from 1, and its headers.
	// Nil is 200 for each.
	answer func(n int64) (int, http.Header)
	// takes is how long an exchange takes.
	takes time.Duration
}

func (e *exchanger) RoundTrip(req *http.Request) (*http.Response, error) {
	n := e.calls.Add(1)
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(e.takes):
	}
	code, header := http.StatusOK, http.Header{}
	if e.answer != nil {
		code, header = e.answer(n)
	}
	body := fmt.Sprintf(`{"token":"jwt-%d","expires_at":%d}`, n, time.Now().Add(time.Hour).Unix())
	if code != http.StatusOK {
		body = "refused"
	}
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// process is the token source of one process that shares cache.
func (e *exchanger) process(cache machine.TokenCache) *tokens {
	return newTokens("https://exchange.test/token", &http.Client{Transport: e}, cache)
}

func limitedUntil(last int64) func(int64) (int, http.Header) {
	return func(n int64) (int, http.Header) {
		if n <= last {
			return http.StatusTooManyRequests, http.Header{}
		}
		return http.StatusOK, http.Header{}
	}
}

// save puts an entry for key in cache.
func save(cache machine.TokenCache, src *tokens, key string, saved machine.SavedToken) {
	cache.Update(src.entry(key), func(machine.SavedToken) machine.SavedToken { return saved })
}

// Fifty commands started at once make one exchange. Refused, they make one
// more, once the retry time comes.
func TestCallersShareAnExchangeAndItsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refused   int64
		exchanges int64
		took      time.Duration
	}{
		{"taken", 0, 1, 0},
		{"refused once", 1, 2, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &exchanger{answer: limitedUntil(tc.refused), takes: time.Second}
				cache := machine.NewMemoryTokens()
				started := time.Now()
				var wg sync.WaitGroup
				for range 50 {
					src := e.process(cache)
					// Two calls in each process.
					for range 2 {
						wg.Go(func() {
							if _, err := src.get(t.Context(), "bxd_k", tokenWait); err != nil {
								t.Error(err)
							}
						})
					}
				}
				wg.Wait()
				if n := e.calls.Load(); n != tc.exchanges {
					t.Errorf("%d exchanges, want %d", n, tc.exchanges)
				}
				if took := time.Since(started); took < tc.took || took > tc.took+5*time.Second {
					t.Errorf("took %s, want about %s", took, tc.took)
				}
			})
		})
	}
}

// A key that stays refused fails with boxd's 429 inside the 90 seconds, after
// two exchanges however many calls wait.
func TestALastingRateLimitIsReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{answer: limitedUntil(1000)}
		cache := machine.NewMemoryTokens()
		started := time.Now()
		var wg sync.WaitGroup
		for range 20 {
			src := e.process(cache)
			wg.Go(func() {
				_, err := src.get(t.Context(), "bxd_k", tokenWait)
				if err == nil || !strings.Contains(err.Error(), "429") || errors.Is(err, machine.ErrUnavailable) {
					t.Errorf("%v, want boxd's 429, which is not ErrUnavailable", err)
				}
			})
		}
		wg.Wait()
		if took := time.Since(started); took > tokenWait {
			t.Errorf("took %s, more than %s", took, tokenWait)
		}
		if n := e.calls.Load(); n != 2 {
			t.Errorf("%d exchanges, want 2", n)
		}
	})
}

// A call does not wait for a retry time that its own context ends before.
func TestARetryTimePastTheDeadlineIsNotWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{answer: limitedUntil(1000)}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		started := time.Now()
		src := e.process(nil)
		for range 2 {
			if _, err := src.get(ctx, "bxd_k", tokenWait); !errors.Is(err, errRateLimited) {
				t.Fatalf("%v, want the 429", err)
			}
		}
		if took := time.Since(started); took != 0 {
			t.Errorf("waited %s", took)
		}
		if n := e.calls.Load(); n != 1 {
			t.Errorf("%d exchanges, want 1", n)
		}
	})
}

// While a renewal cannot be had, a token that has not expired is used at
// once, until it expires. A key that is refused for good is not covered.
func TestALiveTokenOutlastsARefusedRenewal(t *testing.T) {
	for code, used := range map[int]bool{
		http.StatusTooManyRequests:     true,
		http.StatusBadGateway:          true,
		http.StatusServiceUnavailable:  true,
		http.StatusGatewayTimeout:      true,
		http.StatusInternalServerError: false,
		http.StatusUnauthorized:        false,
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &exchanger{answer: func(int64) (int, http.Header) { return code, http.Header{} }}
				cache := machine.NewMemoryTokens()
				src := e.process(cache)
				save(cache, src, "bxd_k", machine.SavedToken{Token: "saved", Expires: time.Now().Add(4 * time.Minute)})
				started := time.Now()
				got, err := src.get(t.Context(), "bxd_k", tokenWait)
				if used != (err == nil && got.bearer == "saved" && got.saved) {
					t.Fatalf("token %q, saved %v: %v; want the saved token used: %v", got.bearer, got.saved, err, used)
				}
				if time.Since(started) != 0 {
					t.Errorf("waited %s", time.Since(started))
				}
				time.Sleep(4 * time.Minute)
				if got, err := src.get(t.Context(), "bxd_k", tokenWait); err == nil {
					t.Errorf("used %q after it expired", got.bearer)
				}
			})
		})
	}
}

// An entry's lock that is held longer than a call may wait fails the call,
// saying so, and does not delay one that has a token.
func TestALockHeldTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{}
		cache := machine.NewMemoryTokens()
		src := e.process(cache)
		release := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			cache.Update(src.entry("bxd_k"), func(s machine.SavedToken) machine.SavedToken { <-release; return s })
		})
		synctest.Wait()
		started := time.Now()
		_, err := src.get(t.Context(), "bxd_k", tokenWait)
		if err == nil || !strings.Contains(err.Error(), "another call or process is exchanging the key") {
			t.Errorf("%v, want the lock named", err)
		}
		if took := time.Since(started); took != tokenWait {
			t.Errorf("waited %s, want %s", took, tokenWait)
		}
		src.see(src.entry("bxd_k"), machine.SavedToken{Token: "live", Expires: time.Now().Add(time.Minute)})
		started = time.Now()
		if got, err := src.get(t.Context(), "bxd_k", tokenWait); err != nil || got.bearer != "live" || time.Since(started) != 0 {
			t.Errorf("token %q after %s: %v, want the live one at once", got.bearer, time.Since(started), err)
		}
		close(release)
		wg.Wait()
		if n := e.calls.Load(); n != 0 {
			t.Errorf("%d exchanges without the lock", n)
		}
	})
}

// A call whose context ends stops waiting, and leaves the exchange another
// call is making alone.
func TestACallThatGivesUpLeavesTheOthersExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{takes: 10 * time.Second}
		src := e.process(nil)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := src.get(t.Context(), "bxd_k", tokenWait); err != nil {
				t.Error(err)
			}
		})
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := src.get(ctx, "bxd_k", tokenWait); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%v, want the caller's deadline", err)
		}
		wg.Wait()
		if n := e.calls.Load(); n != 1 {
			t.Errorf("%d exchanges, want 1", n)
		}
	})
}

// An exchange that hangs gives up the lock after 30 seconds.
func TestAnExchangeHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{takes: time.Hour}
		started := time.Now()
		if _, err := e.process(nil).get(t.Context(), "bxd_k", tokenWait); err == nil || time.Since(started) != exchangeLimit {
			t.Errorf("after %s: %v, want an error after %s", time.Since(started), err, exchangeLimit)
		}
	})
}

// A retry time further ahead than a 429 sets, as after the clock was set
// back, keeps nobody waiting, and does not hide a real one.
func TestARetryTimeTooFarAheadIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{answer: limitedUntil(1)}
		cache := machine.NewMemoryTokens()
		src := e.process(cache)
		save(cache, src, "bxd_k", machine.SavedToken{RetryAt: time.Now().Add(time.Hour)})
		started := time.Now()
		if _, err := src.get(t.Context(), "bxd_k", tokenWait); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took != retryMost {
			t.Errorf("took %s, want the %s of the one real 429", took, retryMost)
		}
		if n := e.calls.Load(); n != 2 {
			t.Errorf("%d exchanges, want 2", n)
		}
	})
}

// A 429 leaves the token an entry holds for the other processes.
func TestA429KeepsTheEntrysToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &exchanger{answer: limitedUntil(1000)}
		cache := machine.NewMemoryTokens()
		src := e.process(cache)
		save(cache, src, "bxd_k", machine.SavedToken{Token: "saved", Expires: time.Now().Add(time.Minute)})
		for range 3 {
			if got, err := e.process(cache).get(t.Context(), "bxd_k", tokenWait); err != nil || got.bearer != "saved" {
				t.Fatalf("token %q: %v, want the saved one", got.bearer, err)
			}
		}
		if n := e.calls.Load(); n != 1 {
			t.Errorf("%d exchanges, want 1: the others see its retry time", n)
		}
	})
}

// Dropping a refused token leaves one that another process has just renewed.
func TestDropLeavesANewerToken(t *testing.T) {
	cache := machine.NewMemoryTokens()
	src := (&exchanger{}).process(cache)
	hour := time.Now().Add(time.Hour)
	save(cache, src, "bxd_k", machine.SavedToken{Token: "old", Expires: hour})
	old, err := src.get(t.Context(), "bxd_k", tokenWait)
	if err != nil || old.bearer != "old" {
		t.Fatalf("token %q: %v", old.bearer, err)
	}
	save(cache, src, "bxd_k", machine.SavedToken{Token: "new", Expires: hour})
	src.drop(old)
	if got, err := src.get(t.Context(), "bxd_k", tokenWait); err != nil || got.bearer != "new" {
		t.Fatalf("token %q: %v, want the other process's", got.bearer, err)
	}
	save(cache, src, "bxd_k", machine.SavedToken{Token: "old", Expires: hour})
	src.drop(old)
	if left := cache.Load(old.entry); left.Token != "" {
		t.Fatal("the refused token is still in the cache")
	}
}

// Another key and another cluster have entries of their own.
func TestAnEntryIsOneKeysAtOneExchange(t *testing.T) {
	a, b := newTokens("https://a", nil, nil), newTokens("https://b", nil, nil)
	if a.entry("bxd_1") == a.entry("bxd_2") || a.entry("bxd_1") == b.entry("bxd_1") {
		t.Fatal("two keys or two clusters share an entry")
	}
	if strings.Contains(a.entry("bxd_1"), "bxd_") {
		t.Fatal("an entry's name has the key in it")
	}
}

func TestRetryAfter(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"": retryMost, "soon": retryMost, "7": 7 * time.Second, "0": retryLeast, "-5": retryLeast, "3600": retryMost,
		time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat): retryLeast,
		time.Now().Add(time.Hour).UTC().Format(http.TimeFormat):  retryMost,
	} {
		if got := retryAfter(http.Header{"Retry-After": {value}}); got != want {
			t.Errorf("Retry-After %q: %s, want %s", value, got, want)
		}
	}
}

// keyedFake is a fake boxd with an API key, and the count of its exchanges.
// limit, when set, is asked first, and refuses the exchange with the
// Retry-After it returns.
func keyedFake(t *testing.T, limit func() string) (*fakeAPI, machine.KeySource, *atomic.Int64) {
	t.Helper()
	d, fake := fakeDriver(t, t.TempDir())
	key, err := d.IssueKey(t.Context(), machine.IssueRequest{Name: "cli", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var exchanges atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		if limit != nil {
			if after := limit(); after != "" {
				w.Header().Set("Retry-After", after)
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		}
		fake.serveTokens(w, r)
	}))
	t.Cleanup(server.Close)
	fake.tokenURL = server.URL
	return fake, machine.StaticKey(key), &exchanges
}

func (f *fakeAPI) revokeTokens() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.keys.jwts)
}

// A saved token that boxd refuses is replaced within the call. One this
// process got itself is not: its refusal is the caller's, and the next call
// exchanges the key.
func TestARefusedSavedTokenIsReplacedWithinTheCall(t *testing.T) {
	fake, keys, exchanges := keyedFake(t, nil)
	fake.tokens = machine.NewMemoryTokens()
	first := fakeKeyed(t, fake, machine.DefaultPool, keys)
	if _, err := first.Instances(t.Context()); err != nil {
		t.Fatal(err)
	}
	fake.revokeTokens()
	second := fakeKeyed(t, fake, machine.DefaultPool, keys)
	if _, err := second.Instances(t.Context()); err != nil {
		t.Fatalf("a saved token boxd refuses: %v, want it replaced", err)
	}
	if n := exchanges.Load(); n != 2 {
		t.Fatalf("%d exchanges, want 2", n)
	}
	fake.revokeTokens()
	api, err := second.api.Account()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listedState(t.Context(), api, "vm"); !errors.Is(err, machine.ErrUnauthorized) || status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a token of its own boxd refuses: %v, want ErrUnauthorized", err)
	}
	if n := exchanges.Load(); n != 2 {
		t.Fatalf("%d exchanges, want 2", n)
	}
	if _, err := listedState(t.Context(), api, "vm"); err != nil {
		t.Fatalf("the call after a refusal: %v", err)
	}
}

// The minute a failed create has to destroy its machine starts once the
// driver has a token, so a rate limit longer than it leaves no machine.
func TestDestroyWaitsForATokenBeforeItsMinute(t *testing.T) {
	was := appearLimit
	appearLimit = 500 * time.Millisecond
	t.Cleanup(func() { appearLimit = was })
	var limited atomic.Bool
	fake, keys, _ := keyedFake(t, func() string {
		if limited.CompareAndSwap(true, false) {
			return "2"
		}
		return ""
	})
	d := fakeKeyed(t, fake, machine.DefaultPool, keys)
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "left"})
	if err != nil {
		t.Fatal(err)
	}
	held, err := d.api.credential(t.Context(), tokenWait)
	if err != nil {
		t.Fatal(err)
	}
	d.api.tokens.drop(held)
	limited.Store(true)
	if err := d.destroyVM(inst.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if limited.Load() || len(fake.vms) != 0 {
		t.Fatalf("limit not met: %v; %d machines left", limited.Load(), len(fake.vms))
	}
}

// A command's first call may be the one that reads its key's kind, whose
// credential is pinned. A saved token that boxd refuses there is replaced too.
func TestACreateReplacesARefusedSavedToken(t *testing.T) {
	fake, keys, exchanges := keyedFake(t, nil)
	fake.tokens = machine.NewMemoryTokens()
	if _, err := fakeKeyed(t, fake, machine.DefaultPool, keys).Instances(t.Context()); err != nil {
		t.Fatal(err)
	}
	fake.revokeTokens()
	if _, err := fakeKeyed(t, fake, machine.DefaultPool, keys).Create(t.Context(), machine.InstanceSpec{Name: "dev"}); err != nil {
		t.Fatalf("a create with a saved token boxd refuses: %v, want it replaced", err)
	}
	if n := exchanges.Load(); n != 2 {
		t.Fatalf("%d exchanges, want 2", n)
	}
}

// A call made with the credential whose kind was read is never made with
// another, which may be a key's of the other kind. The refused token is
// dropped all the same, so the next call has a new one.
func TestAPinnedCallIsNotMadeWithAnotherToken(t *testing.T) {
	fake, keys, exchanges := keyedFake(t, nil)
	fake.tokens = machine.NewMemoryTokens()
	if _, err := fakeKeyed(t, fake, machine.DefaultPool, keys).Instances(t.Context()); err != nil {
		t.Fatal(err)
	}
	d := fakeKeyed(t, fake, machine.DefaultPool, keys)
	cred, err := d.api.credential(t.Context(), tokenWait)
	if err != nil {
		t.Fatal(err)
	}
	if !cred.saved {
		t.Fatal("the token of another process does not read as saved")
	}
	fake.revokeTokens()
	api, err := d.api.Account()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listedState(withCredential(t.Context(), cred), api, "vm"); !errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("a pinned token boxd refuses: %v, want ErrUnauthorized", err)
	}
	if n := exchanges.Load(); n != 1 {
		t.Fatalf("%d exchanges, want 1", n)
	}
	if next, err := d.api.credential(t.Context(), tokenWait); err != nil || next.bearer == cred.bearer {
		t.Fatalf("the next credential: the refused token %v, %v, want a new one", next.bearer == cred.bearer, err)
	}
}

// A machine is destroyed with the token that made it while the key cannot be
// exchanged. Once boxd refuses that token, the minute to destroy the machine
// starts again when the current key has a token.
func TestTheMakerWaitsForNoToken(t *testing.T) {
	was := appearLimit
	appearLimit = 500 * time.Millisecond
	t.Cleanup(func() { appearLimit = was })
	for _, refused := range []bool{false, true} {
		var limited atomic.Bool
		fake, keys, exchanges := keyedFake(t, func() string {
			if limited.CompareAndSwap(true, false) {
				return "2"
			}
			return ""
		})
		d := fakeKeyed(t, fake, machine.DefaultPool, keys)
		inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "left"})
		if err != nil {
			t.Fatal(err)
		}
		cred, kind, err := d.keyKind(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		forgetToken(d)
		if refused {
			fake.revokeTokens()
		}
		before := exchanges.Load()
		limited.Store(true)
		if err := d.destroyVM(inst.ID, true, &maker{cred: cred, kind: kind}); err != nil {
			t.Fatalf("maker refused %v: %v", refused, err)
		}
		want := int64(0)
		if refused {
			want = 2
		}
		if n := exchanges.Load() - before; n != want {
			t.Errorf("maker refused %v: %d exchanges, want %d", refused, n, want)
		}
		if all, _ := sharedMachines(fake); all != 0 {
			t.Errorf("maker refused %v: %d machines left", refused, all)
		}
	}
}

// A saved token boxd refuses once its kind has been read made no machine, so
// the create is sent again as the kind of the key's new token, which may be
// another where the key was replaced behind a stand-in.
func TestACreateRefusedAfterItsKindIsSentAgain(t *testing.T) {
	for _, restored := range []bool{false, true} {
		_, fake := fakeDriver(t, t.TempDir())
		fake.tokens = machine.NewMemoryTokens()
		member, org := fakeKeyOfKind(fake, "member"), fakeKeyOfKind(fake, "org")
		keys := machine.StaticKey(member)
		first := fakeKeyed(t, fake, machine.DefaultPool, keys)
		spec := machine.InstanceSpec{Name: "dev"}
		if restored {
			base, err := commitFresh(t.Context(), first, "base")
			if err != nil {
				t.Fatal(err)
			}
			spec.From = &base
		} else if _, err := first.Instances(t.Context()); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		fake.onVars = func() {
			once.Do(func() {
				fake.revokeTokens()
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.keys.byID[member.ID].secret = "bxd_retired"
				fake.keys.byID[org.ID].secret = member.Secret
			})
		}
		if _, err := fakeKeyed(t, fake, machine.DefaultPool, keys).Create(t.Context(), spec); err != nil {
			t.Fatalf("restored %v: %v", restored, err)
		}
		if all, shared := sharedMachines(fake); all != 1 || shared != 1 {
			t.Errorf("restored %v: %d machines, %d shared, want the org key's one", restored, all, shared)
		}
	}
}

// TestACreateSentAgainIsCheckedForTheNewKind: a create refused after its kind
// was read is sent again only if a key of the new token's kind may make it.
// An org key fences no VM and gives no pool URL.
func TestACreateSentAgainIsCheckedForTheNewKind(t *testing.T) {
	for name, spec := range map[string]machine.InstanceSpec{
		"fenced":            {Name: "dev", Egress: &machine.EgressTo{Instance: "target"}},
		"a strict pool URL": {Name: "dev", URLs: machine.URLRequests{Pool: machine.URLRequest{Mode: machine.URLOn, Strict: true}}},
	} {
		_, fake := fakeDriver(t, t.TempDir())
		fake.tokens = machine.NewMemoryTokens()
		member, org := fakeKeyOfKind(fake, "member"), fakeKeyOfKind(fake, "org")
		keys := machine.StaticKey(member)
		// The target is on its network already, so a fenced create only
		// reads it.
		d := fakeKeyed(t, fake, machine.DefaultPool, keys)
		if _, err := holdsAccount(d).Create(t.Context(), machine.InstanceSpec{Name: "target"}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "other", Egress: &machine.EgressTo{Instance: "target"}}); err != nil {
			t.Fatal(err)
		}
		// An org key takes the member key's place, and boxd refuses the
		// saved token, once the member key's create has been allowed.
		var once sync.Once
		replace := func() {
			once.Do(func() {
				clear(fake.keys.jwts)
				fake.keys.byID[member.ID].secret = "bxd_retired"
				fake.keys.byID[org.ID].secret = member.Secret
			})
		}
		if spec.Egress != nil {
			fake.onGetVM = replace
		} else {
			fake.onVars = func() {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				replace()
			}
		}
		_, err := fakeKeyed(t, fake, machine.DefaultPool, keys).Create(t.Context(), spec)
		if !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%s: %v, want ErrUnsupported", name, err)
		}
		if all, _ := sharedMachines(fake); all != 2 {
			t.Errorf("%s: %d machines, want the first two alone", name, all)
		}
	}
}

// TestACreateWithNoTokenForItsFenceIsUndoneAtOnce: a machine whose fence, or
// whose restore's networks, could not be set for want of a token runs
// unfenced, so nothing waits for a token again before it is removed.
func TestACreateWithNoTokenForItsFenceIsUndoneAtOnce(t *testing.T) {
	was := tokenWait
	tokenWait = 3 * time.Second
	t.Cleanup(func() { tokenWait = was })
	for _, restored := range []bool{false, true} {
		var limited atomic.Bool
		fake, keys, exchanges := keyedFake(t, func() string {
			if limited.Load() {
				return "2"
			}
			return ""
		})
		first := fakeKeyed(t, fake, machine.DefaultPool, keys)
		spec := machine.InstanceSpec{Name: "dev"}
		left := 0
		if restored {
			base, err := commitFresh(t.Context(), first, "base")
			if err != nil {
				t.Fatal(err)
			}
			spec.From = &base
		} else {
			fencedTarget(t, first)
			spec.Egress = &machine.EgressTo{Instance: "target"}
			left = 1
		}
		key, err := keys(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Another key takes the key's place once boxd has made the machine,
		// and every exchange of it is refused for the rate limit.
		var before atomic.Int64
		replaced := func(context.Context) (machine.Key, error) {
			if all, _ := sharedMachines(fake); all == left {
				return key, nil
			}
			if limited.CompareAndSwap(false, true) {
				before.Store(exchanges.Load())
			}
			return machine.Key{ID: "next", Secret: "bxd_next"}, nil
		}
		_, err = fakeKeyed(t, fake, machine.DefaultPool, replaced).Create(t.Context(), spec)
		if !errors.Is(err, errRateLimited) {
			t.Errorf("restored %v: %v, want the rate limit", restored, err)
		}
		// One wait exchanges the key, sleeps for the 429's 2 s, and exchanges
		// it once more, with no time left for a third.
		if n := exchanges.Load() - before.Load(); n != 2 {
			t.Errorf("restored %v: %d exchanges after the machine was made, want the 2 of one wait", restored, n)
		}
		if all, _ := sharedMachines(fake); all != left {
			t.Errorf("restored %v: %d machines left, want %d", restored, all, left)
		}
	}
}

// Reading the kind waits for a token, and for the one that replaces it, no
// longer than one call does in all.
func TestReadingTheKindWaitsNoLongerThanACall(t *testing.T) {
	was := tokenWait
	tokenWait = 3 * time.Second
	t.Cleanup(func() { tokenWait = was })
	fake, keys, _ := keyedFake(t, func() string { return "2" })
	fake.tokens = machine.NewMemoryTokens()
	d := fakeKeyed(t, fake, machine.DefaultPool, keys)
	key, err := keys(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Another process was answered a 429, and then saves a token boxd
	// refuses, which the first wait ends with.
	save(fake.tokens, d.api.tokens, key.Secret, machine.SavedToken{RetryAt: time.Now().Add(2 * time.Second)})
	time.AfterFunc(time.Second, func() {
		save(fake.tokens, d.api.tokens, key.Secret, machine.SavedToken{Token: "stale", Expires: time.Now().Add(time.Hour)})
	})
	started := time.Now()
	_, _, err = d.keyKind(t.Context())
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Errorf("%v, want boxd's 429", err)
	}
	if took := time.Since(started); took > tokenWait+500*time.Millisecond {
		t.Errorf("waited %s, want at most %s", took, tokenWait)
	}
}
