package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTransient(t *testing.T) {
	for _, tc := range []struct {
		name, out, want string
	}{
		{
			// The failure CI saw at the merge of #356 (vm#361).
			name: "stream reset",
			out:  `go: github.com/kkHAIKE/contextcheck@v1.1.6: read "https://proxy.golang.org/github.com/kk%21h%21a%21i%21k%21e/contextcheck/@v/v1.1.6.zip": stream error: stream ID 123; INTERNAL_ERROR; received from peer`,
			want: "stream error",
		},
		{
			name: "connection dropped",
			out:  `go: example.com/m@v1.0.0: read "http://127.0.0.1:1/example.com/m/@v/v1.0.0.zip": unexpected EOF`,
			want: "unexpected EOF",
		},
		{
			name: "connection reset on Windows",
			out:  `go: example.com/m@v1.0.0: read "https://proxy.golang.org/example.com/m/@v/v1.0.0.zip": read tcp 10.0.0.2:50000->142.250.0.1:443: wsarecv: An existing connection was forcibly closed by the remote host.`,
			want: "forcibly closed by the remote host",
		},
		{
			name: "proxy 502",
			out:  `go: example.com/m@v1.0.0: reading https://proxy.golang.org/example.com/m/@v/v1.0.0.zip: 502 Bad Gateway`,
			want: "502 Bad Gateway",
		},
		{
			name: "checksum database timeout",
			out:  `verifying example.com/m@v1.0.0: example.com/m@v1.0.0: Get "https://sum.golang.org/lookup/example.com/m@v1.0.0": dial tcp: i/o timeout`,
			want: "i/o timeout",
		},
		{
			name: "checksum mismatch",
			out:  "verifying example.com/m@v1.0.0: checksum mismatch\n\tdownloaded: h1:a\n\tgo.sum:     h1:b\n\nSECURITY ERROR\n",
		},
		{
			name: "missing version",
			out:  `go: example.com/m@v9.0.0: reading https://proxy.golang.org/example.com/m/@v/v9.0.0.info: 404 Not Found`,
		},
		{
			name: "a mismatch beside a reset",
			out:  "go: example.com/a@v1.0.0: read \"x\": unexpected EOF\nverifying example.com/b@v1.0.0: checksum mismatch\nSECURITY ERROR\n",
		},
		{
			name: "no transport failure",
			out:  "go: go.mod:3: unknown directive: frob",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transient(tc.out); got != tc.want {
				t.Errorf("transient = %q, want %q", got, tc.want)
			}
		})
	}
}

// script answers each attempt with the next output in outs, failing every
// one but an empty one.
func script(outs ...string) (attempt, *int) {
	calls := new(int)
	return func(_ context.Context, out io.Writer) error {
		o := outs[*calls]
		*calls++
		if o == "" {
			return nil
		}
		_, _ = io.WriteString(out, o)
		return errors.New("exit status 1")
	}, calls
}

func TestDownloadRetries(t *testing.T) {
	try, calls := script("read: stream error", "read: unexpected EOF", "")
	var log bytes.Buffer
	if err := download(t.Context(), try, 5, time.Millisecond, &log); err != nil {
		t.Fatalf("download: %v\n%s", err, &log)
	}
	if *calls != 3 {
		t.Errorf("ran %d attempts, want 3", *calls)
	}
	if !strings.Contains(log.String(), `failed on "unexpected EOF" (attempt 2 of 5)`) {
		t.Errorf("log does not name the second failure:\n%s", &log)
	}
}

func TestDownloadGivesUp(t *testing.T) {
	try, calls := script("502 Bad Gateway", "502 Bad Gateway", "502 Bad Gateway", "")
	err := download(t.Context(), try, 3, time.Millisecond, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `failed 3 times, the last on "502 Bad Gateway"`) {
		t.Fatalf("download = %v, want it to give up after 3 attempts", err)
	}
	if *calls != 3 {
		t.Errorf("ran %d attempts, want 3", *calls)
	}
}

func TestDownloadDoesNotRetryAPermanentFailure(t *testing.T) {
	try, calls := script("checksum mismatch\nSECURITY ERROR", "")
	err := download(t.Context(), try, 5, time.Millisecond, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not retried") {
		t.Fatalf("download = %v, want a failure not retried", err)
	}
	if *calls != 1 {
		t.Errorf("ran %d attempts, want 1", *calls)
	}
}

func TestDownloadStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	try := func(context.Context, io.Writer) error {
		cancel()
		return errors.New("signal: interrupt")
	}
	if err := download(ctx, try, 5, time.Hour, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("download = %v, want context.Canceled", err)
	}
}

const (
	flakyPath    = "example.com/flaky"
	flakyVersion = "v1.0.0"
)

// flakyZip is the module zip of flakyPath at flakyVersion.
func flakyZip(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for name, body := range map[string]string{
		"go.mod":   "module " + flakyPath + "\n",
		"flaky.go": "package flaky\n\n// Padding so a cut lands mid-body: " + strings.Repeat("x", 4096) + "\n",
	} {
		w, err := zw.Create(flakyPath + "@" + flakyVersion + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// flakyProxy is a GOPROXY serving flakyPath at flakyVersion that answers
// the module's zip as fault says for its first cuts requests: "cut" sends
// half of it and drops the connection, as a proxy resetting its stream
// mid-download does; "404" says it has no such version. It counts the zip
// requests in zips.
func flakyProxy(t *testing.T, fault string, cuts int64) (url string, zips *atomic.Int64) {
	t.Helper()
	body := flakyZip(t)
	zips = new(atomic.Int64)
	prefix := "/" + flakyPath + "/@v/" + flakyVersion
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case prefix + ".info":
			_, _ = io.WriteString(w, `{"Version":"`+flakyVersion+`","Time":"2026-01-01T00:00:00Z"}`)
		case prefix + ".mod":
			_, _ = io.WriteString(w, "module "+flakyPath+"\n")
		case prefix + ".zip":
			if zips.Add(1) > cuts {
				_, _ = w.Write(body)
				return
			}
			switch fault {
			case "404":
				http.NotFound(w, r)
			case "cut":
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body[:len(body)/2])
				w.(http.Flusher).Flush()
				conn, _, err := http.NewResponseController(w).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, zips
}

// mainModule writes a module requiring flakyPath at flakyVersion and
// returns go mod download in it, through proxy, into a module cache of its
// own.
func mainModule(t *testing.T, proxy string) attempt {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go on PATH")
	}
	dir := t.TempDir()
	gomod := "module example.com/main\n\ngo 1.21\n\nrequire " + flakyPath + " " + flakyVersion + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	return goModDownload(dir, []string{
		"GOPROXY=" + proxy,
		"GOMODCACHE=" + filepath.Join(t.TempDir(), "mod"),
		"GOFLAGS=-modcacherw",
		"GOSUMDB=off",
		"GONOSUMDB=",
		"GONOSUMCHECK=",
		"GOPRIVATE=",
		"GONOPROXY=",
		"GOWORK=off",
		"GOTOOLCHAIN=local",
	})
}

// TestGoModDownloadRetriesACutDownload is vm#361 end to end: the real go
// command, whose first fetch of a module's zip the proxy cuts off, as
// proxy.golang.org resetting its stream did, then serves whole.
func TestGoModDownloadRetriesACutDownload(t *testing.T) {
	proxy, zips := flakyProxy(t, "cut", 1)
	var log bytes.Buffer
	if err := download(t.Context(), mainModule(t, proxy), 5, time.Millisecond, &log); err != nil {
		t.Fatalf("download: %v\n%s", err, &log)
	}
	t.Logf("go mod download, through a proxy that cut its first fetch:\n%s", &log)
	if n := zips.Load(); n != 2 {
		t.Errorf("the zip was fetched %d times, want 2\n%s", n, &log)
	}
	if !regexp.MustCompile(`go mod download failed on "[^"]+" \(attempt 1 of 5\)`).MatchString(log.String()) {
		t.Errorf("log does not say the first attempt failed in transit:\n%s", &log)
	}
}

func TestGoModDownloadDoesNotRetryAMissingVersion(t *testing.T) {
	proxy, zips := flakyProxy(t, "404", 1)
	var log bytes.Buffer
	err := download(t.Context(), mainModule(t, proxy), 5, time.Millisecond, &log)
	if err == nil || !strings.Contains(err.Error(), "not retried") {
		t.Fatalf("download = %v, want a failure not retried\n%s", err, &log)
	}
	if n := zips.Load(); n != 1 {
		t.Errorf("the zip was fetched %d times, want 1\n%s", n, &log)
	}
}

// A command line that runs Go on modules: the go command's own build, test,
// run and the like, a tool it runs (but task, which is built before any
// target runs), and the scripts and variables that run go themselves.
var runsGo = regexp.MustCompile(`(?:^|[\s;'"(|&])go (?:-C \S+ )?(build|test|vet|run|generate|install|list|mod|tool \S+)|\{\{\.PREBUILT_TOOL\}\}|scripts/test-driver\.sh`)

// TestTaskfileDownloadsFirst holds the Taskfile to the rule mod:download
// keeps: every target whose own commands run Go depends on it, so a target
// added or changed to run Go cannot fetch a module unretried.
func TestTaskfileDownloadsFirst(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	header := regexp.MustCompile(`^  ([a-z][\w:-]*):$`)
	type target struct {
		goLine string
		deps   bool
	}
	targets := map[string]*target{}
	var cur *target
	inTasks := false
	for line := range strings.SplitSeq(string(b), "\n") {
		if line == "tasks:" {
			inTasks = true
			continue
		}
		if !inTasks {
			continue
		}
		if m := header.FindStringSubmatch(line); m != nil {
			cur = &target{}
			targets[m[1]] = cur
			continue
		}
		trimmed := strings.TrimSpace(line)
		if cur == nil || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "desc:") {
			continue
		}
		if line == "      - mod:download" {
			cur.deps = true
		}
		if m := runsGo.FindStringSubmatch(line); m != nil && m[1] != "tool task" && cur.goLine == "" {
			cur.goLine = trimmed
		}
	}
	if len(targets) < 10 || targets["mod:download"] == nil {
		t.Fatalf("read %d targets from Taskfile.yml, mod:download among them: %v", len(targets), targets["mod:download"] != nil)
	}
	for name, tg := range targets {
		if name == "mod:download" || tg.goLine == "" || tg.deps {
			continue
		}
		t.Errorf("target %s runs Go (%s) but does not depend on mod:download", name, tg.goLine)
	}
	for _, name := range []string{"test", "build", "build:lint-tool", "check:vet", "release:binary"} {
		if tg := targets[name]; tg == nil || tg.goLine == "" {
			t.Errorf("target %s is not seen to run Go; the test's reading of the Taskfile is broken", name)
		}
	}
}
