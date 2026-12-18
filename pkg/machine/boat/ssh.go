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
	"sync"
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

// tcpDial is a dialFunc through dial, the embedder's dialer where one is
// set (machine.Config.Dialer).
func tcpDial(dial machine.DialFunc) dialFunc {
	return func(ctx context.Context, addr string) (net.Conn, error) { return dial(ctx, "tcp", addr) }
}

// defaultUser is the account Boat's SSH server takes where its answer names
// none (SshKeyResponse.sshUser's example).
const defaultUser = "user"

// handshakeLimit bounds an SSH connection's handshake.
const handshakeLimit = 30 * time.Second

// sshTarget is a sandbox's SSH server as Boat answered once the driver's
// key was installed: the account it lets in, its address, its host key.
type sshTarget struct {
	user, addr string
	host       ssh.PublicKey
}

// installKey installs the driver's key on the sandbox (POST .../sshkey)
// and returns its SSH server. A sandbox that runs no server yet is
// machine.ErrUnreachable, so a caller waits it out.
func (d *Driver) installKey(ctx context.Context, id string) (sshTarget, error) {
	access, err := d.api.authorize(ctx, id, d.key.public)
	if err != nil {
		if isConflict(err) {
			return sshTarget{}, fmt.Errorf("%w: %w", machine.ErrUnreachable, err)
		}
		return sshTarget{}, err
	}
	host, _, _, _, err := ssh.ParseAuthorizedKey([]byte(access.HostKey))
	if err != nil {
		return sshTarget{}, fmt.Errorf("boat: sandbox %s's host key %q: %w", id, access.HostKey, err)
	}
	addr := access.addr()
	if addr == "" {
		return sshTarget{}, fmt.Errorf("%w: boat: sandbox %s has no SSH address yet", machine.ErrUnreachable, id)
	}
	user := access.User
	if user == "" {
		user = defaultUser
	}
	return sshTarget{user: user, addr: addr, host: host}, nil
}

// hostKeyAlgorithms are the signature algorithms of a host key of type
// typ, so the handshake asks the server for the pinned key's own.
func hostKeyAlgorithms(typ string) []string {
	if typ == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{typ}
}

// dialSSH opens an SSH connection to the sandbox's server, through the
// driver's dialer, as the account Boat named, pinned to the host key Boat
// answered with. A server not listening yet, or refusing the key, is
// machine.ErrUnreachable, so a caller waits it out.
func (d *Driver) dialSSH(ctx context.Context, id string, t sshTarget) (*ssh.Client, error) {
	dialCtx, cancel := context.WithTimeout(ctx, handshakeLimit)
	defer cancel()
	conn, err := d.dial(dialCtx, t.addr)
	if err != nil {
		return nil, fmt.Errorf("%w: boat: sandbox %s's SSH server at %s: %w", machine.ErrUnreachable, id, t.addr, err)
	}
	deadline, _ := dialCtx.Deadline()
	_ = conn.SetDeadline(deadline)
	config := &ssh.ClientConfig{
		User:              t.user,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(d.key.signer)},
		HostKeyCallback:   ssh.FixedHostKey(t.host),
		HostKeyAlgorithms: hostKeyAlgorithms(t.host.Type()),
		Timeout:           handshakeLimit,
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, t.addr, config)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: boat: SSH to sandbox %s at %s: %w", machine.ErrUnreachable, id, t.addr, err)
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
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

// sshProcess is a process in an SSH session on a connection of its own,
// as machine.Process: the connection closes when the process ends or is
// closed.
type sshProcess struct {
	session        *ssh.Session
	client         *ssh.Client
	stdin          io.WriteCloser
	stdout, stderr io.Reader
	closeOnce      sync.Once
	closeErr       error
	// exited is set once the session's end has been read (waited).
	exited atomic.Bool
	// kill kills the process as root (guestMachine.killProcess).
	kill    func() error
	release sync.Once
}

// waited records how the session ended, and closes its connection. Only
// an exit status says the process ended: a session cut off (its
// connection lost) leaves it running, for Close to kill.
func (p *sshProcess) waited(err error) {
	if _, exit := errors.AsType[*ssh.ExitError](err); err == nil || exit {
		p.exited.Store(true)
	}
	p.closeClient()
}

func (p *sshProcess) closeClient() {
	p.release.Do(func() {
		if p.client != nil {
			_ = p.client.Close()
		}
	})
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
	p.waited(err)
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

// Close kills the process, unless it has ended, and ends its session and
// connection. A signal over SSH reaches only sudo, which forwards no
// SIGKILL, so the kill is a command of its own, as root (kill). Its answer
// says whether the process is gone: nil once the kill worked or the
// process had exited, else the kill's error, since the process may still
// run. Ending the session says nothing about the process, so its error is
// not the answer. Every Close returns the first's, a second one made while
// the first runs waiting for it.
func (p *sshProcess) Close() error {
	p.closeOnce.Do(func() {
		if !p.exited.Load() {
			if p.kill == nil {
				p.closeErr = errors.New("boat: the guest's process has no kill, so it may still run")
			} else {
				p.closeErr = p.kill()
				// A kill that failed while the process ended found it gone.
				if p.closeErr != nil && p.exited.Load() {
					p.closeErr = nil
				}
			}
		}
		_ = p.session.Close()
		p.closeClient()
	})
	return p.closeErr
}
