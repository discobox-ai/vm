// Package guest is the protocol between disco-vm on the host and the disco-vm
// agent inside a guest, and both of its ends.
//
// The agent is the same disco-vm binary, built for the guest's OS, run as
// `disco-vm guest`. It is how the drivers that list machine.Capabilities.Agent
// (vz, hcs, docker, fake) implement machine.Guest: Client speaks to it over
// the driver's private channel. It listens on one stream port: AF_VSOCK in
// macOS and Linux guests, and hvsocket in Windows guests, whose service ID is
// the port mapped through the standard vsock template (winio.VsockServiceID).
// A port number therefore means the same thing on every hypervisor. Relay
// serves the same protocol from any machine.Guest, which is how the engine's
// shim gives other processes its machine's.
//
// HTTP/1.1 is the application protocol, as it is for every discobox guest
// service. Exec upgrades its connection to a framed byte stream so a process's
// stdio and exit code share one connection:
//
//	POST /v1/exec      machine.ExecRequest → 101 disco-vm-exec, then frames
//	GET  /v1/files     ?path=P → tar of P, rooted at P's base name
//	PUT  /v1/files     ?path=D, tar body → extracted into directory D
//	POST /v1/shutdown  ?reboot=1 → 202, then the guest powers off or reboots
//	GET  /v1/info      → machine.GuestInfo
//	GET  /v1/health    → 200 once the agent can serve
//
// An exec's Close is a FrameKill, which the guest answers with FrameKilled,
// so the host learns whether the process is gone (machine.Process.Close).
// The frames are new to protocol 1, not a new protocol: an agent or a shim
// from before them sends no KillHeader, and a Close to it reports at once
// that the kill was not confirmed (ADR 26-12-09-731).
package guest

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Protocol is the version of this protocol, which the agent reports in its
// info. It moves whenever a change to the protocol means a host and an agent
// on either side of it cannot work together, so a driver that hands the
// guest its agent at every boot (vz's Linux guests) refuses one that reports
// another (CheckProtocol). It is not the build's version, which is the main
// module's: an embedder's in a program that embeds the engine, and "dev" for
// any two builds with no VCS data.
const Protocol = 1

// AgentPort is the agent's port on every guest. It is above 1024, as discobox
// requires of guest vsock ports, and clear of discobox's own 3001-3004.
const AgentPort uint32 = 7300

// DisplayPort is a Windows guest's desktop, streamed to a viewer on the host
// (ServeDisplay).
const DisplayPort uint32 = 7301

// ServicePort is the guest port of an instance's one service on the drivers
// that pick a fixed one (machine.Service).
const ServicePort uint32 = 7302

// TargetPort is the port on the host a fenced guest dials (DialHost) to reach
// the one instance its fence names (machine.EgressTo), where the hypervisor
// boots the guest with no network device: the shim splices each connection
// into that instance's service. It is neither AgentPort nor ServicePort,
// since libkrun maps each guest port one way, and those two are the host's
// way in.
const TargetPort uint32 = 7303

// DialablePort reports whether a caller may dial port in a guest
// (machine.Machine.Dial): the agent's and the service's, on every driver, and
// no other (ADR 26-11-03-247). libkrun reaches a guest port from the host only if it was
// mapped at boot, so no driver reaches more.
func DialablePort(port uint32) bool { return port == AgentPort || port == ServicePort }

// UpgradeExec is the Upgrade token of an exec connection.
const UpgradeExec = "disco-vm-exec"

// KillHeader, set to "1" on an exec's 101, says the guest answers FrameKill.
// An agent or a shim from before FrameKill sets none, and a Client then
// answers Close at once that the kill is not confirmed, rather than wait
// killWait for an answer that cannot come.
const KillHeader = "Disco-Vm-Exec-Kill"

// upgradedExec is the 101 an agent or a relay answers an exec with.
const upgradedExec = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + UpgradeExec + "\r\n" + KillHeader + ": 1\r\n\r\n"

// Frame types. Host-to-guest types are below 10 and guest-to-host types are
// 10 and above, so a frame read in the wrong direction is caught as a
// protocol error rather than misread.
const (
	FrameStdin    byte = 0 // payload: bytes for the process's stdin
	FrameStdinEOF byte = 1 // no payload: close the process's stdin
	// 2 was FrameResize, a terminal's size: exec has no terminal now, and
	// the agent ignores a frame type it does not know.

	FrameKill byte = 3 // no payload: kill the process, and answer FrameKilled

	FrameStdout byte = 10 // payload: bytes
	FrameStderr byte = 11 // payload: bytes
	FrameExit   byte = 12 // payload: exit code int32, big-endian; ends the session, the process gone
	FrameError  byte = 13 // payload: message, then optionally NUL and a machine sentinel's code (errorPayload); the process could not be run or waited for; ends the session, the process gone unless a FrameKilled with an error came before it
	// FrameKilled answers FrameKill, or comes unasked before a FrameError
	// whose process could not be killed: an empty payload is the process
	// gone, killed or already exited, and any other is why it may still run
	// (errorPayload). It may come before or after the session's last frame,
	// FrameExit or FrameError, and only the first one counts.
	FrameKilled byte = 14
)

// maxFrame bounds a frame so a corrupt length cannot allocate gigabytes.
const maxFrame = 1 << 20

// WriteFrame writes one frame: type, big-endian uint32 length, payload.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	var header [5]byte
	header[0] = typ
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > maxFrame {
		return 0, nil, fmt.Errorf("guest: frame of %d bytes exceeds %d", size, maxFrame)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return header[0], payload, nil
}

// killedPayload is FrameKilled's payload for a kill's error: empty for the
// process gone.
func killedPayload(err error) []byte {
	if err == nil {
		return nil
	}
	if payload := errorPayload(err); len(payload) > 0 && payload[0] != 0 {
		return payload
	}
	return []byte("the kill failed")
}

func exitPayload(code int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(code)))
	return b[:]
}

// decodeExec reads an exec request. One that asks for a terminal, as a host
// built before ADR 26-12-03-648 may, is refused with machine.ErrUnsupported
// rather than run with pipes the caller did not ask for.
func decodeExec(r io.Reader) (machine.ExecRequest, error) {
	var req struct {
		machine.ExecRequest
		TTY bool `json:"tty"`
	}
	if err := json.NewDecoder(r).Decode(&req); err != nil {
		return machine.ExecRequest{}, err
	}
	if req.TTY {
		return machine.ExecRequest{}, fmt.Errorf("guest: exec with a terminal: %w", machine.ErrUnsupported)
	}
	return req.ExecRequest, nil
}
