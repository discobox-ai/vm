package daytona

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// fakeGuests are the fake's sandboxes as processes on this host, each
// confined to a root directory of its own, as boxd's and archil's fakes run
// theirs: a toolbox command runs for real, there, as the driver's command
// line asks, as sh reads it, and the files API reads and writes below the
// root. The driver's scripts (info, the copies) run for real with sh, their
// paths resolved below the root (runScript); only sync, which would flush
// the host's disks, and the sudo and env -C every line starts with are
// not run.
type fakeGuests struct {
	dir string
	// stall, when over 0, stops every log stream after that many bytes and
	// holds it open, never closed: Daytona's toolbox may leave a stream
	// open after its command has ended.
	stall int
	// refuse, when set, answers 500 to starting a command whose line it
	// matches, as a toolbox that fails or a session deleted meanwhile does.
	refuse func(line string) bool

	mu       sync.Mutex
	commands map[string]*fakeCommand         // by ID
	sessions map[string][]context.CancelFunc // by sandbox ID and session
	next     int
}

// fakeCommand is a command a session runs, and its log as the toolbox keeps
// it: each run of stdout or stderr after its marker.
type fakeCommand struct {
	done chan struct{}
	code int

	mu             sync.Mutex
	log            []byte
	stdout, stderr bytes.Buffer
}

// output is a writer of one of a command's streams into its log.
func (c *fakeCommand) output(stderr bool) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		marker, buf := stdoutMarker, &c.stdout
		if stderr {
			marker, buf = stderrMarker, &c.stderr
		}
		c.log = append(append(c.log, marker...), p...)
		return buf.Write(p)
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// follow streams the command's log over a WebSocket as it grows, a byte at
// a time where it can, so markers split across messages, and closes the
// stream normally once the command has ended and its log is sent.
func (c *fakeCommand) follow(w http.ResponseWriter, r *http.Request, stall int) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow() //nolint:errcheck // the test's own stream
	sent := 0
	for {
		c.mu.Lock()
		log := append([]byte(nil), c.log[sent:]...)
		c.mu.Unlock()
		if stall > 0 {
			log = log[:max(0, min(len(log), stall-sent))]
			if sent >= stall {
				<-r.Context().Done()
				return
			}
		}
		for len(log) > 0 {
			n := min(2, len(log)) // two bytes a message: every marker splits somewhere
			if conn.Write(r.Context(), websocket.MessageBinary, log[:n]) != nil {
				return
			}
			log, sent = log[n:], sent+n
		}
		select {
		case <-c.done:
			c.mu.Lock()
			rest := len(c.log) - sent
			c.mu.Unlock()
			if rest == 0 {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
		case <-r.Context().Done():
			return
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// realGuests makes f's sandboxes run their commands on this host.
func (f *fakeAPI) realGuests(dir string) {
	f.guests = &fakeGuests{dir: dir, commands: map[string]*fakeCommand{}, sessions: map[string][]context.CancelFunc{}}
	// The driver's scripts run for real; hostname answers the sandbox's
	// name, as a guest's would.
	bin := filepath.Join(dir, ".bin")
	if err := os.MkdirAll(bin, 0o755); err == nil {
		_ = os.WriteFile(filepath.Join(bin, "hostname"), []byte("#!/bin/sh\nprintf '%s\\n' \"$FAKE_DAYTONA_HOSTNAME\"\n"), 0o755) //nolint:gosec // G306: the fake's stub, an executable
	}
}

// bin is the directory of the fake's stubs, first on its scripts' PATH.
func (g *fakeGuests) bin() string { return filepath.Join(g.dir, ".bin") }

func (g *fakeGuests) root(id string) string { return filepath.Join(g.dir, id) }

// snapRoot is where a snapshot keeps the root it copied.
func (g *fakeGuests) snapRoot(id string) string { return filepath.Join(g.dir, ".snapshots", id) }

// made gives a new sandbox its root.
func (g *fakeGuests) made(id string) error {
	for _, dir := range []string{"var/tmp", "var/lib"} {
		if err := os.MkdirAll(filepath.Join(g.root(id), dir), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// stopped ends a sandbox's commands, as a stop or a delete does.
func (g *fakeGuests) stopped(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, cancels := range g.sessions {
		if strings.HasPrefix(key, id+"/") {
			for _, cancel := range cancels {
				cancel()
			}
			delete(g.sessions, key)
		}
	}
}

// gone removes a deleted sandbox's root.
func (g *fakeGuests) gone(id string) {
	g.stopped(id)
	_ = os.RemoveAll(g.root(id))
}

// serve is the toolbox of a running sandbox, with no lock of the fake's
// held: an upload streams for as long as its writer writes.
func (g *fakeGuests) serve(f *fakeAPI, w http.ResponseWriter, r *http.Request, id, op string) {
	root := g.root(id)
	switch {
	case op == "/process/session" && r.Method == http.MethodPost:
		w.WriteHeader(http.StatusCreated)
	case strings.HasSuffix(op, "/exec"):
		var body struct {
			Command string `json:"command"`
		}
		if err := decodeJSON(r, &body); err != nil {
			http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
			return
		}
		if g.refuse != nil && g.refuse(body.Command) {
			http.Error(w, `{"error":"refused"}`, http.StatusInternalServerError)
			return
		}
		session := strings.TrimSuffix(strings.TrimPrefix(op, "/process/session/"), "/exec")
		ctx, cancel := context.WithCancel(context.Background())
		cmd := &fakeCommand{done: make(chan struct{})}
		g.mu.Lock()
		g.next++
		cmdID := strconv.Itoa(g.next)
		g.commands[cmdID] = cmd
		g.sessions[id+"/"+session] = append(g.sessions[id+"/"+session], cancel)
		g.mu.Unlock()
		go func() {
			defer close(cmd.done)
			cmd.code = runFake(ctx, root, g.bin(), f.name(id), body.Command, cmd.output(false), cmd.output(true))
		}()
		f.json(w, map[string]string{"cmdId": cmdID})
	case strings.Contains(op, "/command/"):
		_, rest, _ := strings.Cut(op, "/command/")
		n, logs := strings.CutSuffix(rest, "/logs")
		g.mu.Lock()
		cmd := g.commands[n]
		g.mu.Unlock()
		if cmd == nil {
			http.Error(w, `{"error":"no command"}`, http.StatusNotFound)
			return
		}
		if logs && r.URL.Query().Get("follow") == "true" {
			cmd.follow(w, r, g.stall)
			return
		}
		select {
		case <-cmd.done:
		default:
			if logs {
				f.writeLogs(w, r, "", "")
			} else {
				f.json(w, map[string]any{"id": n}) // no exitCode while it runs
			}
			return
		}
		if logs {
			cmd.mu.Lock()
			out, errOut := cmd.stdout.String(), cmd.stderr.String()
			cmd.mu.Unlock()
			f.writeLogs(w, r, out, errOut)
			return
		}
		f.json(w, map[string]any{"id": n, "exitCode": cmd.code})
	case strings.HasPrefix(op, "/process/session/") && r.Method == http.MethodDelete:
		session := strings.TrimPrefix(op, "/process/session/")
		g.mu.Lock()
		for _, cancel := range g.sessions[id+"/"+session] {
			cancel()
		}
		delete(g.sessions, id+"/"+session)
		g.mu.Unlock()
	case op == "/files/upload-v2" && r.Method == http.MethodPost:
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, `{"error":"no file"}`, http.StatusBadRequest)
			return
		}
		defer file.Close()
		path := guest.Resolve(root, r.URL.Query().Get("path"))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			http.Error(w, `{"error":"mkdir"}`, http.StatusInternalServerError)
			return
		}
		out, err := os.Create(path) //nolint:gosec // G304: below the fake sandbox's root
		if err == nil {
			_, err = io.Copy(out, file)
			err = errors.Join(err, out.Close())
		}
		if err != nil {
			http.Error(w, `{"error":"write"}`, http.StatusInternalServerError)
		}
	case op == "/files/download" && r.Method == http.MethodGet:
		http.ServeFile(w, r, guest.Resolve(root, r.URL.Query().Get("path")))
	default:
		http.NotFound(w, r)
	}
}

// runFake runs a line the driver's command made, in root, and returns its
// exit code.
func runFake(ctx context.Context, root, bin, name, line string, stdout, stderr io.Writer) int {
	req, input, err := parseCommand(line)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "fake daytona: %v", err)
		return 127
	}
	resolve := func(path string) string { return guest.Resolve(root, path) }
	switch {
	case slices.Equal(req.Argv, []string{"sync"}):
		// The host's disks are not the guest's to flush.
		return 0
	case isScript(req, infoScript), isScript(req, copyInScript), isScript(req, copyOutScript):
		return runScript(ctx, bin, name, req, resolve, stdout, stderr)
	case len(req.Argv) == 4 && slices.Equal(req.Argv[:3], []string{"rm", "-f", "--"}):
		_ = os.Remove(resolve(req.Argv[3]))
		return 0
	}
	if input != os.DevNull {
		input = resolve(input)
	}
	in, err := os.Open(input)
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 1
	}
	defer in.Close()
	cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = resolve(req.Dir)
	cmd.Env = append(append(os.Environ(), guest.RootEnv+"="+root), req.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, stdout, stderr
	err = cmd.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 127
	}
	return 0
}

// runScript runs one of the driver's scripts as the guest would, with sh,
// its path arguments resolved in the guest's root and the fake's stubs
// first on PATH (hostname answers the sandbox's name). sudo and env -C,
// which wrap every command, are read but not run: the test's host has no
// root to give.
func runScript(ctx context.Context, bin, name string, req machine.ExecRequest, resolve func(string) string, stdout, stderr io.Writer) int {
	args := []string{"-c", req.Argv[2], "sh"}
	for _, arg := range req.Argv[4:] {
		args = append(args, resolve(arg))
	}
	cmd := exec.CommandContext(ctx, "sh", args...) //nolint:gosec // G204: the driver's own scripts
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_DAYTONA_HOSTNAME="+name)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 127
	}
	return 0
}

// isScript reports whether req runs the driver's script text.
func isScript(req machine.ExecRequest, text string) bool {
	return len(req.Argv) >= 4 && req.Argv[0] == "sh" && req.Argv[1] == "-c" && req.Argv[2] == text
}

// parseCommand reads back a line command made, and the file it reads, with
// sh as the guest's shell would read it: a parser written from the
// driver's own idea of the line would agree with the driver's mistakes
// (the root REVIEW.md, from boxd's fake).
func parseCommand(line string) (machine.ExecRequest, string, error) {
	head, input, ok := strings.CutLast(line, " <")
	if !ok {
		return machine.ExecRequest{}, "", fmt.Errorf("no input in %q", line)
	}
	words, err := shWords(head)
	if err != nil {
		return machine.ExecRequest{}, "", err
	}
	inputs, err := shWords(input)
	if err != nil {
		return machine.ExecRequest{}, "", err
	}
	if len(inputs) != 1 {
		return machine.ExecRequest{}, "", fmt.Errorf("input of %q is not one word: %q", line, inputs)
	}
	if len(words) < 11 || !slices.Equal(words[:4], []string{"sudo", "-n", "-H", "-u"}) || !slices.Equal(words[5:8], []string{"--", "env", "-C"}) || words[9] != "--" {
		return machine.ExecRequest{}, "", fmt.Errorf("unknown command %q", line)
	}
	req := machine.ExecRequest{User: words[4], Dir: words[8]}
	rest := words[10:]
	for len(rest) > 0 && strings.Contains(rest[0], "=") {
		req.Env, rest = append(req.Env, rest[0]), rest[1:]
	}
	if len(rest) == 0 {
		return machine.ExecRequest{}, "", fmt.Errorf("no argv in %q", line)
	}
	req.Argv = rest
	return req, inputs[0], nil
}

// shWords is the words sh reads in text, each as printf gets it.
func shWords(text string) ([]string, error) {
	out, err := exec.CommandContext(context.Background(), "sh", "-c", `printf '%s\0' `+text).Output() //nolint:gosec // G204: the driver's own line, read by sh as the guest would
	if err != nil {
		return nil, fmt.Errorf("sh read %q: %w", text, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// TestCommandLinesAreWhatShRuns: every word of a command line comes back
// from sh as the driver meant it, however it needs quoting.
func TestCommandLinesAreWhatShRuns(t *testing.T) {
	odd := []string{"it's", "a b", "$HOME", "`id`", `back\slash`, "*", "", "x\ny", "-n", "<in", "'"}
	req := machine.ExecRequest{Argv: append([]string{"printf"}, odd...), Env: []string{"K=it's a $V"}, Dir: "/w d", User: "o'brien"}
	got, input, err := parseCommand(command(req, "/var/tmp/dvm-stdin-ab"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Argv, req.Argv) || !slices.Equal(got.Env, req.Env) || got.Dir != req.Dir || got.User != req.User || input != "/var/tmp/dvm-stdin-ab" {
		t.Fatalf("sh read %+v <%q, want %+v", got, input, req)
	}
}

// TestCopyOutGivesTheTarToTheToolbox runs copyOutScript with sh: the tar is
// its owner's alone, and given to SUDO_USER, the toolbox's user, who
// downloads it; one that can't be given is removed, and the copy fails.
func TestCopyOutGivesTheTarToTheToolbox(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "proof.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(sudoUser, tar string) error {
		cmd := exec.CommandContext(context.Background(), "sh", "-c", copyOutScript, "sh", src, tar) //nolint:gosec // G204: the driver's own script
		cmd.Env = append(os.Environ(), "SUDO_USER="+sudoUser)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	tar := filepath.Join(dir, "out.tar")
	if err := run(me.Username, tar); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(tar)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the tar: %v, %v: want mode 0600", info, err)
	}
	gone := filepath.Join(dir, "gone.tar")
	if err := run("no-such-user-dvm", gone); err == nil {
		t.Fatal("a tar that can't be given: the copy passed")
	}
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a tar that can't be given is left: %v", err)
	}
}
