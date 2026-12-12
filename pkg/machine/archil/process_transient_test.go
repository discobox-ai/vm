package archil

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"

	"github.com/discobox-ai/vm/pkg/machine"
)

// flakyProcessAPI is a process API that answers its first refuse handshakes
// with status, and ends its first drop connections after "started", before
// "exit". Every later process enters and answers as infoScript does.
func flakyProcessAPI(t *testing.T, status, refuse, drop int) *api {
	t.Helper()
	var dials, starts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sandboxes/sb1/connections" {
			_, _ = io.WriteString(w, `{"success":true,"data":{"url":"ws://`+r.Host+`/process"}}`)
			return
		}
		if int(dials.Add(1)) <= refuse {
			w.WriteHeader(status)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"started","process_id":"p1"}`))
		if int(starts.Add(1)) <= drop {
			return
		}
		out := leaseMarker + "7\x00" + enteredMarker + "x86_64\nhost\n"
		frame := append(binary.BigEndian.AppendUint64([]byte{1}, 0), out...)
		_ = c.Write(ctx, websocket.MessageBinary, frame)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","status":"exited","exit_code":0}`))
		_, _, _ = c.Read(ctx)
	}))
	t.Cleanup(srv.Close)
	return &api{base: srv.URL, keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "k"}), http: srv.Client()}
}

func TestARefusedSignedURLIsSignedAndDialedAgain(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		a := flakyProcessAPI(t, status, 1, 0)
		conn, err := a.dialProcess(context.Background(), "sb1")
		if err != nil {
			t.Errorf("handshake refused once with %d: %v, want a second dial", status, err)
			continue
		}
		_ = conn.CloseNow()
	}
}

func TestASignedURLThatStaysRefusedIsUnavailable(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		a := flakyProcessAPI(t, status, 1<<30, 0)
		_, err := a.dialProcess(context.Background(), "sb1")
		if !errors.Is(err, machine.ErrUnavailable) {
			t.Errorf("handshake always refused with %d: %v, want ErrUnavailable", status, err)
		}
	}
}

func TestAProcessLostBeforeItsExitIsUnavailable(t *testing.T) {
	m := newMachine(flakyProcessAPI(t, 0, 0, 1<<30), "sb1", "vm")
	code, err := machine.Run(context.Background(), m, machine.ExecRequest{Argv: []string{"make"}}, nil, io.Discard, io.Discard)
	if !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("a connection lost before exit: %d, %v, want ErrUnavailable", code, err)
	}
}

func TestInfoRunsAgainAfterALostConnection(t *testing.T) {
	m := newMachine(flakyProcessAPI(t, 0, 0, 1), "sb1", "vm")
	info, err := m.Info(context.Background())
	if err != nil || info.Hostname != "host" {
		t.Fatalf("info after one lost connection: %+v, %v, want it run again", info, err)
	}
}
