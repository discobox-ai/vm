// Command disco-vm-moddownload downloads every module go.mod requires, the
// tools' too, retrying with a backoff when the module proxy fails in transit:
// a stream it resets, a connection it drops, a 5xx it answers. The Taskfile's
// mod:download runs it before any target that runs Go, so a CI job's builds
// find their modules on disk and never fetch one unretried (vm#361). Go keeps
// nothing of a failed download, so the next attempt fetches it whole. A
// failure the proxy did not cause, such as a checksum mismatch or a version
// it does not have, fails on the first attempt.
//
//	disco-vm-moddownload [-attempts 5] [-delay 5s] [-dir DIR]
//
// -dir names the module to download for, the working directory's by
// default: push:agent builds each commit it releases from a worktree of
// that commit, whose go.mod can differ.
//
// It imports only the standard library, so `go run` builds it with no
// module to download.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"
)

const name = "disco-vm-moddownload"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	attempts := fs.Int("attempts", 5, "the most times to run go mod download")
	delay := fs.Duration("delay", 5*time.Second, "the wait before the second attempt, doubled before each after it")
	dir := fs.String("dir", "", "the module's directory, the working directory unless set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *attempts < 1 || *delay < 0 {
		return errors.New("usage: " + name + " [-attempts N] [-delay D] [-dir DIR]")
	}
	return download(ctx, goModDownload(*dir, nil), *attempts, *delay, os.Stderr)
}

// attempt runs go mod download once, writing its output to out.
type attempt func(ctx context.Context, out io.Writer) error

// goModDownload runs go mod download in dir (the working directory when
// empty), with env added to this process's environment.
func goModDownload(dir string, env []string) attempt {
	return func(ctx context.Context, out io.Writer) error {
		cmd := exec.CommandContext(ctx, "go", "mod", "download")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		cmd.Stdout = out
		cmd.Stderr = out
		return cmd.Run()
	}
}

// download runs try until it succeeds, fails for a reason other than the
// proxy failing in transit, or has run attempts times, waiting delay before
// the second attempt and twice as long before each after it. Each attempt's
// output goes to log as it runs.
func download(ctx context.Context, try attempt, attempts int, delay time.Duration, log io.Writer) error {
	for n := 1; ; n++ {
		var out bytes.Buffer
		err := try(ctx, io.MultiWriter(log, &out))
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cause := transient(out.String())
		if cause == "" {
			return fmt.Errorf("go mod download failed, and not in transit, so it is not retried (its output is above): %w", err)
		}
		if n >= attempts {
			return fmt.Errorf("go mod download failed %d times, the last on %q from the module proxy (its output is above): %w", n, cause, err)
		}
		fmt.Fprintf(log, "%s: go mod download failed on %q (attempt %d of %d); retrying in %s\n", name, cause, n, attempts, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// Failures of the transport between go and the module proxy or checksum
// database, which the same request can get past a moment later. The proxy
// resetting an HTTP/2 stream mid-download is the one CI saw (vm#361).
var transients = []string{
	"stream error",
	"unexpected EOF",
	"connection reset",
	"connection refused",
	// Windows words a reset, a refusal and a dial timeout so.
	"forcibly closed by the remote host",
	"actively refused it",
	"did not properly respond after a period of time",
	"broken pipe",
	"i/o timeout",
	"TLS handshake timeout",
	"timeout awaiting response headers",
	"Client.Timeout exceeded",
	"http2: client connection lost",
	"server misbehaving",
	"Temporary failure in name resolution",
	"429 Too Many Requests",
	"500 Internal Server Error",
	"502 Bad Gateway",
	"503 Service Unavailable",
	"504 Gateway Timeout",
}

// Failures no retry gets past. Several modules download at once, so one
// can fail on these while another fails in transit; these win.
var permanents = []string{
	"SECURITY ERROR",
	"checksum mismatch",
	"404 Not Found",
	"410 Gone",
	"unknown revision",
	"invalid version",
}

// transient returns the transport failure go mod download's output names, or
// "" when it names none, or names one no retry gets past.
func transient(out string) string {
	for _, p := range permanents {
		if strings.Contains(out, p) {
			return ""
		}
	}
	for _, t := range transients {
		if strings.Contains(out, t) {
			return t
		}
	}
	return ""
}
