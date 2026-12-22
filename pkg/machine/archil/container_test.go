package archil

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ContainerImageEnv names an image the container test runs the fake's
// sandboxes in, such as debian:sid, with Docker: set, a sandbox of the fake
// is a container whose PID 1 is sh, as Archil's guest's PID 1 is Archil's
// own init, and the driver's lines run in it as Archil runs them.
const ContainerImageEnv = "DISCO_VM_ARCHIL_CONTAINER_IMAGE"

// fakeInit is the containers' PID 1, standing in for /opt/archil/init: sh,
// which starts each service Archil's supervisor holds and has not had
// stopped, as Archil's init does at a boot, and then waits.
const fakeInit = `#!/bin/sh
for f in /var/lib/fake-archil/services/*; do
	case ${f##*/} in *.*) continue ;; esac
	[ -f "$f" ] && [ ! -f "$f.disabled" ] && /opt/archil/archil-client services start "${f##*/}"
done
trap 'exit 0' TERM
while :; do sleep 1 & wait $!; done
`

// fakeArchilGrace is how long the fake's stop waits for a service it sent
// TERM before it kills it, as Archil's waits about 30 s (vm#217).
const fakeArchilGrace = 30

// fakeArchilClient stands in for Archil's archil-client: services, where a
// service is its argv in a file of the root disk, which a fork carries, run
// again whenever it exits, and started at every boot by fakeInit; sync,
// which flushes a mount; and halt, the fake's own, which plays Archil's
// stop: no service is run again, each is sent TERM, and the stop waits for
// them to exit for up to $2 seconds, failing if one outlives that. A service's restart loop's PID is in
// <name>.loop, and the PID of its process in <name>.pid; what happened to it
// (started, failed and restarting, stopped), an event and its message a
// line, is in <name>.events, which services events prints as Archil does,
// a JSON object a line, and its output, which services logs prints, in
// <name>.logs; both take --lines, which the stand-in ignores, and a get
// answers a part of Archil's answer (getActive): enabled, false once
// stopped, and state.status active or inactive. services stop sends a service TERM, as Archil's stop does,
// kills its loop, and disables it, as Archil's does (<name>.disabled), so
// no later boot starts it.
const fakeArchilClient = `#!/bin/sh
d=/var/lib/fake-archil/services
case $1 in
sync) exec sync -f "$2" ;;
halt)
	for l in "$d"/*.loop; do [ -f "$l" ] && kill -KILL "$(cat "$l")" 2>/dev/null; done
	pids=$(cat "$d"/*.pid 2>/dev/null)
	[ -n "$pids" ] || exit 0
	kill -TERM $pids 2>/dev/null
	i=0
	while [ $i -lt $(($2 * 10)) ]; do
		up=
		for p in $pids; do kill -0 "$p" 2>/dev/null && up=1; done
		[ -n "$up" ] || exit 0
		sleep 0.1; i=$((i + 1))
	done
	echo "a service outlived the stop's grace of $2 s" >&2
	exit 4 ;;
services) ;;
*) echo "fake archil-client: $*" >&2; exit 2 ;;
esac
case $2 in
get)
	[ -f "$d/$3" ] || { echo "archil-sandbox: service not found" >&2; exit 1; }
	s=inactive
	kill -0 "$(cat "$d/$3.pid" 2>/dev/null)" 2>/dev/null && s=active
	e=true
	[ -f "$d/$3.disabled" ] && e=false
	printf '{"enabled":%s,"name":"%s","state":{"restart_count":0,"status":"%s"}}\n' "$e" "$3" "$s" ;;
events | logs)
	eval "n=\${$#}"
	[ -f "$d/$n" ] || { echo "archil-sandbox: service not found" >&2; exit 1; }
	[ "$2" = logs ] && { cat "$d/$n.logs" 2>/dev/null; exit 0; }
	while read -r e m; do
		printf '{"service":"%s","event":"%s","message":"%s"}\n' "$n" "$e" "$m"
	done < "$d/$n.events" ;;
stop)
	kill -KILL "$(cat "$d/$3.loop")" 2>/dev/null
	p=$(cat "$d/$3.pid") && kill -TERM "$p" 2>/dev/null
	i=0
	while kill -0 "$p" 2>/dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
	: > "$d/$3.disabled"
	echo stopped stopped >> "$d/$3.events" ;;
create)
	n=$3; shift 3
	[ "$1" = -- ] && shift
	[ -e "$d/$n" ] && { echo "a service named $n exists" >&2; exit 1; }
	mkdir -p "$d" && printf '%s\0' "$@" > "$d/$n" || exit
	exec "$0" services start "$n" ;;
start)
	setsid sh -c 'echo $$ > "$1.loop"; while :; do echo started started >> "$1.events"; xargs -0 sh -c '\''echo $$ > "$0.pid"; exec "$@"'\'' "$1" < "$1" >> "$1.logs" 2>&1; echo failed exit-code >> "$1.events"; echo restarting restarting >> "$1.events"; sleep 1; done' sh "$d/$3" </dev/null >/dev/null 2>&1 &
	;;
*) echo "fake archil-client: services $2" >&2; exit 2 ;;
esac
`

// fakeContainers runs the fake's sandboxes as Docker containers: a root disk
// is a container's, a fork a container of its source committed as an image,
// a stop a docker stop, and a disk a directory of the fake's, bound at its
// path once the container has started, as Archil's client mounts a disk in
// a guest that is booting. A sandbox fenced to nothing has no network.
type fakeContainers struct {
	t     *testing.T
	image string
	// opt is /opt/archil in every container.
	opt string
	// host is the fake's directory, at /.fake-host in every container.
	host string
}

func newFakeContainers(t *testing.T, f *fakeAPI, image string) *fakeContainers {
	t.Helper()
	c := &fakeContainers{t: t, image: image, opt: t.TempDir(), host: f.dir}
	for name, text := range map[string]string{"init": fakeInit, "archil-client": fakeArchilClient} {
		if err := os.WriteFile(filepath.Join(c.opt, name), []byte(text), 0o755); err != nil { //nolint:gosec // G306: run in the containers
			t.Fatal(err)
		}
	}
	return c
}

func (c *fakeContainers) docker(ctx context.Context, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w: %s", args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}

func containerOf(s *fakeSandbox) string { return "dvm-fake-" + s.id }

// create makes s's container, of image, on no network where its policy
// denies by default: no container here is another's target.
func (c *fakeContainers) create(s *fakeSandbox, image string) error {
	args := []string{
		"create", "--name", containerOf(s), "--hostname", s.name, "--privileged",
		"--volume", c.opt + ":/opt/archil:ro", "--volume", c.host + ":/.fake-host",
		"--entrypoint", "/opt/archil/init",
	}
	var p egressPolicy
	if err := json.Unmarshal(s.network, &p); err == nil && p.Egress != nil && p.Egress.Default == "deny" {
		args = append(args, "--network", "none")
	}
	return c.docker(context.Background(), append(args, image)...)
}

// fork makes s's container from src's root disk.
func (c *fakeContainers) fork(src, s *fakeSandbox) error {
	image := "dvm-fake-fork:" + s.id[len(s.id)-12:]
	if err := c.docker(context.Background(), "commit", containerOf(src), image); err != nil {
		return err
	}
	return c.create(s, image)
}

// boot starts s's container, then binds each disk at its path.
func (c *fakeContainers) boot(f *fakeAPI, s *fakeSandbox) error {
	ctx := context.Background()
	if err := c.docker(ctx, "start", containerOf(s)); err != nil {
		return err
	}
	for _, m := range s.mounts {
		d := f.disk(m.DiskID)
		if d == nil {
			return fmt.Errorf("no disk %s", m.DiskID)
		}
		rel, err := filepath.Rel(c.host, d.dir)
		if err != nil {
			return err
		}
		if err := c.docker(ctx, "exec", containerOf(s), "sh", "-c", `mkdir -p "$1" && mount --bind "$2" "$1"`, "sh", m.Path, "/.fake-host/"+rel); err != nil {
			return err
		}
	}
	return nil
}

// halt stops s's container as Archil stops a sandbox: each service is sent
// TERM and given fakeArchilGrace to exit, and then the container stops. A
// service that outlives the grace fails the test: Archil's stop would have
// waited it out.
func (c *fakeContainers) halt(s *fakeSandbox) {
	if err := c.docker(context.Background(), "exec", containerOf(s), "/opt/archil/archil-client", "halt", strconv.Itoa(fakeArchilGrace)); err != nil {
		c.t.Errorf("halt %s: %v", s.name, err)
	}
	if err := c.docker(context.Background(), "stop", "--time", "5", containerOf(s)); err != nil {
		c.t.Errorf("stop %s: %v", s.name, err)
	}
}

func (c *fakeContainers) remove(s *fakeSandbox) {
	_ = c.docker(context.Background(), "rm", "--force", containerOf(s))
	if s.forkOf != "" {
		_ = c.docker(context.Background(), "rmi", "dvm-fake-fork:"+s.id[len(s.id)-12:])
	}
}

// run runs a process's line in s's container, with sh, as Archil runs it.
func (c *fakeContainers) run(ctx context.Context, s *fakeSandbox, req startRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	args := []string{"exec", "--interactive", "--workdir", cmp.Or(req.Cwd, "/")}
	// Archil gives a sandbox's env to every process; a host whose Docker
	// gives its proxy to a container's PID 1 alone has it passed on.
	if environ, err := exec.CommandContext(ctx, "docker", "exec", containerOf(s), "cat", "/proc/1/environ").Output(); err == nil { //nolint:gosec // G204: the fake's own container
		for kv := range strings.SplitSeq(string(environ), "\x00") {
			if k, _, _ := strings.Cut(kv, "="); strings.HasSuffix(strings.ToLower(k), "_proxy") {
				args = append(args, "--env", kv)
			}
		}
	}
	for k, v := range req.Env {
		args = append(args, "--env", k+"="+v)
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, containerOf(s), "sh", "-c", req.Command)...) //nolint:gosec // G204: the driver's line, run as Archil runs it
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	err := runWithStdin(cmd, stdin)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	return 0, err
}
