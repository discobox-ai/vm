package guest

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Relay serves the agent's protocol from a machine's guest operations, so a
// Client in another process reaches them: the engine's shim serves its
// machine this way. Unlike the agent, it can say that an exec could not
// start before upgrading, and a Client sees that as Exec's error; a
// machine sentinel a process's Wait returns crosses in its FrameError
// (errorPayload), which a Client sees as Wait's. Its copies are
// machine.CopyTo's and CopyFrom's with caps, the guest's driver's: a driver
// without Capabilities.Copy is copied for over its Exec.
func Relay(g machine.Guest, caps machine.Capabilities) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		if _, err := g.Info(r.Context()); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, r *http.Request) {
		info, err := g.Info(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("GET /v1/files", func(w http.ResponseWriter, r *http.Request) {
		stream, err := machine.CopyFrom(r.Context(), caps, g, r.URL.Query().Get("path"))
		if err != nil {
			writeError(w, http.StatusNotFound, err)
			return
		}
		defer stream.Close()
		w.Header().Set("Content-Type", "application/x-tar")
		w.WriteHeader(http.StatusOK)
		// Headers are sent; an error now can only truncate the stream.
		_, _ = io.Copy(w, stream)
	})
	mux.HandleFunc("PUT /v1/files", func(w http.ResponseWriter, r *http.Request) {
		if err := machine.CopyTo(r.Context(), caps, g, r.URL.Query().Get("path"), r.Body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if err := g.Shutdown(r.Context(), r.URL.Query().Get("reboot") == "1"); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /v1/exec", func(w http.ResponseWriter, r *http.Request) {
		req, err := decodeExec(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if len(req.Argv) == 0 {
			writeError(w, http.StatusBadRequest, errors.New("argv is required"))
			return
		}
		p, err := g.Exec(r.Context(), req)
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		defer p.Close()
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString(upgradedExec)
		if err := rw.Flush(); err != nil {
			return
		}
		relayExec(conn, rw.Reader, p)
	})
	return mux
}

// relayExec carries one exec session's frames between a Client and a
// machine's process. The client going away closes the process, and its
// FrameKill closes it and answers with the machine's Close.
func relayExec(conn net.Conn, in *bufio.Reader, p machine.Process) {
	out := &session{conn: conn}
	var reading sync.WaitGroup
	reading.Go(func() {
		for {
			typ, payload, err := ReadFrame(in)
			if err != nil {
				_ = p.Close()
				return
			}
			switch typ {
			case FrameStdin:
				_, _ = p.Write(payload)
			case FrameStdinEOF:
				_ = p.CloseStdin()
			case FrameKill:
				_ = out.send(FrameKilled, killedPayload(p.Close()))
			}
		}
	})
	code, err := p.Wait(frameWriter{out, FrameStdout}, frameWriter{out, FrameStderr})
	if err != nil {
		// A process whose Wait failed may still run, and FrameError says
		// it does not: it is killed first, and a kill that fails is said
		// before it.
		if err := p.Close(); err != nil {
			_ = out.send(FrameKilled, killedPayload(err))
		}
		_ = out.send(FrameError, errorPayload(err))
	} else {
		_ = out.send(FrameExit, exitPayload(code))
	}
	// A close with the client's frames unread (stdin it is still sending
	// to a process that ended) resets the connection, and Windows then
	// drops what the client has not read: the last frame. So only the
	// sending side is closed, and the reader drains the client's frames
	// until it hangs up, as it does once it reads the last frame, or for
	// relayDrain at most. Closing the connection ends the reader.
	if half, ok := conn.(interface{ CloseWrite() error }); ok && half.CloseWrite() == nil {
		_ = conn.SetReadDeadline(time.Now().Add(relayDrain))
	} else {
		_ = conn.Close()
	}
	reading.Wait()
	_ = conn.Close()
}

// relayDrain bounds how long an exec session's relay reads what its client
// still sends after the last frame.
const relayDrain = 5 * time.Second
