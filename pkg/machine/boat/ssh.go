package boat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/pkg/machine"
)

// The guest is reached over SSH (ADR 26-12-08-916 §2): Boat installs a
// public key on a running sandbox and answers with its SSH server's host
// key and address (POST .../sshkey). The driver's key is its own, made in
// memory at New and never written anywhere, and each start and attach
// installs it again, since a resume changes the host key.

// sshKey is the driver's SSH key.
type sshKey struct {
	signer ssh.Signer
	// public is the public key in OpenSSH's authorized_keys form.
	public string
}

func newSSHKey() (*sshKey, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("boat: make an SSH key: %w", err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		return nil, fmt.Errorf("boat: make an SSH key: %w", err)
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " disco-vm"
	return &sshKey{signer: signer, public: public}, nil
}

// dialFunc opens a TCP connection to addr.
type dialFunc func(ctx context.Context, addr string) (net.Conn, error)

func defaultDial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// defaultUser is the account Boat's SSH server takes where its answer names
// none (SshKeyResponse.sshUser's example).
const defaultUser = "user"

// handshakeLimit bounds an SSH connection's handshake.
const handshakeLimit = 30 * time.Second

// dialSSH installs the driver's key on the sandbox and opens an SSH
// connection to it, as the account Boat names, pinned to the host key Boat
// answered with. A sandbox whose server is not listening yet, or refuses
// the key, is machine.ErrUnreachable, so a caller waits it out.
func (d *Driver) dialSSH(ctx context.Context, id string) (*ssh.Client, string, error) {
	access, err := d.api.authorize(ctx, id, d.key.public)
	if err != nil {
		if isConflict(err) {
			return nil, "", fmt.Errorf("%w: %w", machine.ErrUnreachable, err)
		}
		return nil, "", err
	}
	host, _, _, _, err := ssh.ParseAuthorizedKey([]byte(access.HostKey))
	if err != nil {
		return nil, "", fmt.Errorf("boat: sandbox %s's host key %q: %w", id, access.HostKey, err)
	}
	addr := access.addr()
	if addr == "" {
		return nil, "", fmt.Errorf("%w: boat: sandbox %s has no SSH address yet", machine.ErrUnreachable, id)
	}
	user := access.User
	if user == "" {
		user = defaultUser
	}
	dialCtx, cancel := context.WithTimeout(ctx, handshakeLimit)
	defer cancel()
	conn, err := d.dial(dialCtx, addr)
	if err != nil {
		return nil, "", fmt.Errorf("%w: boat: sandbox %s's SSH server at %s: %w", machine.ErrUnreachable, id, addr, err)
	}
	deadline, _ := dialCtx.Deadline()
	_ = conn.SetDeadline(deadline)
	config := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.key.signer)},
		HostKeyCallback: ssh.FixedHostKey(host),
		Timeout:         handshakeLimit,
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		_ = conn.Close()
		return nil, "", fmt.Errorf("%w: boat: SSH to sandbox %s at %s: %w", machine.ErrUnreachable, id, addr, err)
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), user, nil
}

// quote is a word for a POSIX shell: single-quoted, with each ' closed,
// escaped, and opened again.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// commandLine is argv as one command line for the SSH server's shell.
func commandLine(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = quote(a)
	}
	return strings.Join(words, " ")
}

// sshProcess is a process in an SSH session, as machine.Process.
type sshProcess struct {
	session        *ssh.Session
	stdin          io.WriteCloser
	stdout, stderr io.Reader
	closed         atomic.Bool
}

// startProcess starts line in a new session of client, with no terminal
// (ADR 26-12-03-648).
func startProcess(client *ssh.Client, line string) (*sshProcess, error) {
	session, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	p := &sshProcess{session: session}
	if p.stdin, err = session.StdinPipe(); err == nil {
		if p.stdout, err = session.StdoutPipe(); err == nil {
			p.stderr, err = session.StderrPipe()
		}
	}
	if err == nil {
		err = session.Start(line)
	}
	if err != nil {
		_ = session.Close()
		return nil, err
	}
	return p, nil
}

func (p *sshProcess) Write(b []byte) (int, error) { return p.stdin.Write(b) }

func (p *sshProcess) CloseStdin() error { return p.stdin.Close() }

// Wait copies the process's output out until it ends, and returns its exit
// code. A session that ends with no exit status (its connection lost) is an
// error.
func (p *sshProcess) Wait(stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	errs := make(chan error, 1)
	go func() {
		_, err := io.Copy(stderr, p.stderr)
		errs <- err
	}()
	_, outErr := io.Copy(stdout, p.stdout)
	errErr := <-errs
	err := p.session.Wait()
	if exit, ok := errors.AsType[*ssh.ExitError](err); ok {
		return exit.ExitStatus(), nil
	}
	if err != nil {
		return -1, fmt.Errorf("boat: the guest's process: %w", err)
	}
	if err := errors.Join(outErr, errErr); err != nil {
		return -1, fmt.Errorf("boat: the guest's process's output: %w", err)
	}
	return 0, nil
}

// Close kills the process where the server takes a signal, and ends its
// session.
func (p *sshProcess) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	_ = p.session.Signal(ssh.SIGKILL)
	err := p.session.Close()
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
