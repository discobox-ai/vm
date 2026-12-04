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
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// fakeGuests are the fake's sandboxes as processes on this host, each
// confined to a root directory of its own, as boxd's and archil's fakes run
// theirs: a toolbox command runs for real, there, as the driver's command
// line asks, and the files API reads and writes below the root. The
// driver's own scripts (info, the copies, sync) are played by the fake,
// since a host process can't run them as a guest would.
type fakeGuests struct {
	dir string

	mu       sync.Mutex
	commands map[string]*fakeCommand         // by ID
	sessions map[string][]context.CancelFunc // by sandbox ID and session
	next     int
}

// fakeCommand is a command a session runs.
type fakeCommand struct {
	done           chan struct{}
	code           int
	stdout, stderr bytes.Buffer
}

// realGuests makes f's sandboxes run their commands on this host.
func (f *fakeAPI) realGuests(dir string) {
	f.guests = &fakeGuests{dir: dir, commands: map[string]*fakeCommand{}, sessions: map[string][]context.CancelFunc{}}
}

func (g *fakeGuests) root(id string) string { return filepath.Join(g.dir, id) }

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
			cmd.code = runFake(ctx, root, f.name(id), body.Command, &cmd.stdout, &cmd.stderr)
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
		select {
		case <-cmd.done:
		default:
			if logs {
				f.json(w, commandLogs{})
			} else {
				f.json(w, map[string]any{"id": n}) // no exitCode while it runs
			}
			return
		}
		if logs {
			f.json(w, commandLogs{Stdout: cmd.stdout.String(), Stderr: cmd.stderr.String()})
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
func runFake(ctx context.Context, root, name, line string, stdout, stderr io.Writer) int {
	req, input, err := parseCommand(line)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "fake daytona: %v", err)
		return 127
	}
	resolve := func(path string) string { return guest.Resolve(root, path) }
	args := req.Argv[min(4, len(req.Argv)):]
	switch {
	case slices.Equal(req.Argv, []string{"sync"}):
		// The host's disks are not the guest's to flush.
		return 0
	case isScript(req, infoScript):
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = io.WriteString(stdout, arch+"\n"+name+"\n")
		return 0
	case isScript(req, copyInScript):
		tar, err := os.Open(resolve(args[1]))
		if err != nil {
			_, _ = io.WriteString(stderr, err.Error())
			return 2
		}
		err = guest.Unpack(tar, resolve(args[0]))
		_ = tar.Close()
		_ = os.Remove(resolve(args[1]))
		if err != nil {
			_, _ = io.WriteString(stderr, err.Error())
			return 2
		}
		return 0
	case isScript(req, copyOutScript):
		if _, err := os.Lstat(resolve(args[0])); err != nil {
			_, _ = io.WriteString(stderr, args[0]+": no such file or directory")
			return 2
		}
		out, err := os.Create(resolve(args[1]))
		if err == nil {
			err = guest.Pack(out, resolve(args[0]), false)
			err = errors.Join(err, out.Close())
		}
		if err != nil {
			_ = os.Remove(resolve(args[1]))
			_, _ = io.WriteString(stderr, err.Error())
			return 2
		}
		return 0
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

// isScript reports whether req runs the driver's script text.
func isScript(req machine.ExecRequest, text string) bool {
	return len(req.Argv) >= 4 && req.Argv[0] == "sh" && req.Argv[1] == "-c" && req.Argv[2] == text
}

// parseCommand reads back a line command made, and the file it reads.
func parseCommand(line string) (machine.ExecRequest, string, error) {
	words, err := shellWords(line)
	if err != nil {
		return machine.ExecRequest{}, "", err
	}
	if len(words) < 12 || !slices.Equal(words[:4], []string{"sudo", "-n", "-H", "-u"}) || !slices.Equal(words[5:8], []string{"--", "env", "-C"}) || words[9] != "--" {
		return machine.ExecRequest{}, "", fmt.Errorf("unknown command %q", line)
	}
	input, ok := strings.CutPrefix(words[len(words)-1], "<")
	if !ok {
		return machine.ExecRequest{}, "", fmt.Errorf("no input in %q", line)
	}
	req := machine.ExecRequest{User: words[4], Dir: words[8]}
	rest := words[10 : len(words)-1]
	for len(rest) > 0 && strings.Contains(rest[0], "=") {
		req.Env, rest = append(req.Env, rest[0]), rest[1:]
	}
	if len(rest) == 0 {
		return machine.ExecRequest{}, "", fmt.Errorf("no argv in %q", line)
	}
	req.Argv = rest
	return req, input, nil
}

// shellWords splits a line as sh does for words that are single-quoted or
// backslash-escaped, which is how quote writes them.
func shellWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == ' ':
			if inWord {
				words, inWord = append(words, word.String()), false
				word.Reset()
			}
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("unterminated quote in %q", line)
			}
			word.WriteString(line[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case c == '\\' && i+1 < len(line):
			word.WriteByte(line[i+1])
			i++
			inWord = true
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}
