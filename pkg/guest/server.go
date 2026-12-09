package guest

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Server is the guest agent.
type Server struct {
	// Version is reported by Info.
	Version string
	// Root, when set, confines the agent to a directory: guest paths resolve
	// under it and processes start in it. The fake driver sets it; a real
	// guest leaves it empty and the agent sees the whole machine.
	Root string
	// Fake makes shutdown exit the agent instead of powering the machine off.
	Fake bool
	// Exit is called to end a fake guest. It defaults to os.Exit.
	Exit func(code int)
}

// Serve answers requests on l until it is closed.
func (s *Server) Serve(l net.Listener) error {
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second}
	return server.Serve(l)
}

// Handler is the agent's HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/info", s.info)
	mux.HandleFunc("POST /v1/exec", s.exec)
	mux.HandleFunc("GET /v1/files", s.getFiles)
	mux.HandleFunc("PUT /v1/files", s.putFiles)
	mux.HandleFunc("POST /v1/shutdown", s.shutdown)
	return mux
}

func (s *Server) info(w http.ResponseWriter, _ *http.Request) {
	hostname, _ := os.Hostname()
	writeJSON(w, http.StatusOK, machine.GuestInfo{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Hostname: hostname,
		Version:  s.Version,
		Protocol: Protocol,
		Fake:     s.Fake,
	})
}

// resolve maps a guest path onto the agent's filesystem. Without a Root it is
// the identity. With one, a relative path is under Root and an absolute path is
// re-rooted there, its drive letter becoming a directory, so specs can be
// written with the guest's real paths and still run against the fake driver.
func (s *Server) resolve(path string) string { return Resolve(s.Root, path) }

// RootEnv names a fake guest's root to the processes it runs.
const RootEnv = "DISCO_VM_GUEST_ROOT"

// Resolve is where a guest path is on the filesystem of an agent confined to
// root, and the path itself when there is no root.
func Resolve(root, path string) string {
	if root == "" {
		if path == "" {
			return "."
		}
		return path
	}
	if path == "" {
		return root
	}
	if volume := filepath.VolumeName(path); volume != "" {
		path = filepath.Join(strings.TrimSuffix(volume, ":"), path[len(volume):])
	}
	return filepath.Join(root, filepath.Clean(string(filepath.Separator)+path))
}

func (s *Server) getFiles(w http.ResponseWriter, r *http.Request) {
	path := s.resolve(r.URL.Query().Get("path"))
	if _, err := os.Lstat(path); err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	// Headers are sent; an error now can only truncate the stream, which the
	// reader sees as a corrupt tar.
	_ = Pack(w, path, false)
}

func (s *Server) putFiles(w http.ResponseWriter, r *http.Request) {
	dir := s.resolve(r.URL.Query().Get("path"))
	if err := Unpack(r.Body, dir); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) shutdown(w http.ResponseWriter, r *http.Request) {
	reboot := r.URL.Query().Get("reboot") == "1"
	w.WriteHeader(http.StatusAccepted)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	// After the response, so the host learns the request was accepted before
	// the machine (or, for the fake driver, the process) goes away.
	go func() {
		time.Sleep(100 * time.Millisecond)
		if s.Fake {
			exit := s.Exit
			if exit == nil {
				exit = os.Exit
			}
			exit(0)
			return
		}
		if err := powerOff(reboot); err != nil {
			fmt.Fprintf(os.Stderr, "guest: shutdown: %v\n", err)
		}
	}()
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	req, err := decodeExec(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Argv) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("argv is required"))
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("connection cannot be upgraded"))
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString(upgradedExec)
	if err := rw.Flush(); err != nil {
		return
	}
	s.runSession(conn, rw.Reader, req)
}

// session is one exec connection's writer side: frames from several
// goroutines, one at a time.
type session struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *session) send(typ byte, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return WriteFrame(s.conn, typ, payload)
}

// frameWriter is an io.Writer that becomes frames of one type.
type frameWriter struct {
	s   *session
	typ byte
}

func (f frameWriter) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n := min(len(p)-written, maxFrame)
		if err := f.s.send(f.typ, p[written:written+n]); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

func (s *Server) runSession(conn net.Conn, in *bufio.Reader, req machine.ExecRequest) {
	out := &session{conn: conn}
	cmd := exec.Command(req.Argv[0], req.Argv[1:]...) //nolint:gosec,noctx // G204: running the host's command is the agent's job; the session, not a ctx, bounds the process
	cmd.Dir = s.resolve(req.Dir)
	var login []string
	if req.User != "" {
		var release func()
		var err error
		if login, release, err = runAs(cmd, req.User); err != nil {
			_ = out.send(FrameError, []byte(err.Error()))
			return
		}
		defer release()
	}
	// The request's env comes last, so it can override the login's.
	base := os.Environ()
	if !s.Fake {
		base = processEnv()
	}
	if s.Root != "" {
		base = append(base, RootEnv+"="+s.Root)
	}
	cmd.Env = append(append(base, login...), req.Env...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = out.send(FrameError, []byte(err.Error()))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = out.send(FrameError, []byte(err.Error()))
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = out.send(FrameError, []byte(err.Error()))
		return
	}
	if err := cmd.Start(); err != nil {
		_ = out.send(FrameError, []byte(err.Error()))
		return
	}
	var copies sync.WaitGroup
	copies.Add(2)
	go func() { defer copies.Done(); _, _ = io.Copy(frameWriter{out, FrameStdout}, stdout) }()
	go func() { defer copies.Done(); _, _ = io.Copy(frameWriter{out, FrameStderr}, stderr) }()

	// The host's side: stdin, and the connection closing. A host that
	// goes away abandons the process, so it is killed rather than left running
	// with nobody to read it.
	exited := make(chan struct{})
	go func() {
		for {
			typ, payload, err := ReadFrame(in)
			if err != nil {
				select {
				case <-exited:
				default:
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
				}
				return
			}
			switch typ {
			case FrameStdin:
				_, _ = stdin.Write(payload)
			case FrameStdinEOF:
				_ = stdin.Close()
			case FrameKill:
				_ = out.send(FrameKilled, killedPayload(killSession(func() error { return kill(cmd.Process) }, exited)))
			}
		}
	}()

	copies.Wait()
	err = cmd.Wait()
	close(exited)
	_ = out.send(FrameExit, exitPayload(exitCode(err)))
}

// killSession is a session's answer to FrameKill, killing its process with
// kill: nil for a process its session reaped (exited is closed once
// cmd.Wait returns), whether before the kill or within killReap of its
// failing, since Go releases a reaped process's handle and a kill of it is
// then an error, not os.ErrProcessDone, on Windows.
func killSession(kill func() error, exited <-chan struct{}) error {
	select {
	case <-exited:
		return nil
	default:
	}
	err := kill()
	if err != nil {
		// cmd.Wait releases the handle a statement before exited closes:
		// a process reaped just now is seen as one by waiting a moment.
		select {
		case <-exited:
			return nil
		case <-time.After(killReap):
		}
	}
	return err
}

// killReap bounds how long a kill that failed waits for its session to
// reap the process, which says it was gone.
const killReap = time.Second

// kill kills the process. One that already exited, reaped or not, is gone,
// not an error.
func kill(p *os.Process) error {
	err := p.Kill()
	if err == nil || errors.Is(err, os.ErrProcessDone) || exited(p) {
		return nil
	}
	return fmt.Errorf("kill process %d: %w", p.Pid, err)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // the status is already written; a failed body has nowhere to be reported
}

func writeError(w http.ResponseWriter, status int, err error) {
	if code := machine.ErrorCode(err); code != "" {
		w.Header().Set(errorCodeHeader, code)
	}
	http.Error(w, err.Error(), status)
}
