// Package e2e drives the real disco-vm binary through its whole lifecycle:
// install, run, exec, cp, stop, start, commit, create --from, rm.
// On the fake driver it is the neutral proof of everything above the driver
// seam, and it runs on every OS.
//
// $DISCO_VM_DRIVER runs it against a real driver instead. That needs a signed
// binary on macOS ($DISCO_VM_TEST_BINARY) and a persistent state root
// ($DISCO_VM_E2E_ROOT), where the base install is made once, as the
// committed VM e2e-base, and found by every later run. On hcs it also needs a
// Windows ISO ($DISCO_VM_E2E_ISO) and an elevated shell. The docker driver
// installs nothing: e2e-base is a fresh VM of its base, debian:sid or the
// image $DISCO_VM_E2E_IMAGE names, committed, so its state root is optional.
// Nor does libkrun: its base is $DISCO_VM_LIBKRUN_BASE, or its default.
// Nor does boxd: e2e-base is a fresh VM of boxd's default image, or the one
// $DISCO_VM_E2E_IMAGE names, committed as a snapshot. It needs a key
// ($BOXD_API_KEY or $BOXD_TOKEN), and its state root is optional, since boxd
// keeps everything; the pool keeps a run apart. Nor does archil: e2e-base
// is a fresh VM of debian:sid, or the image $DISCO_VM_E2E_IMAGE names, which
// has systemd installed at its Create, committed as its stopped sandbox, so
// every VM made from it, fenced or not, runs systemd with nothing to
// install. It needs $ARCHIL_API_KEY and $ARCHIL_REGION. Nor does daytona:
// e2e-base is a fresh VM of debian:sid, or the image $DISCO_VM_E2E_IMAGE
// names, pulled into the Daytona project, which has systemd installed at its
// Create, committed as a fork of its stopped sandbox. It needs
// $DAYTONA_API_KEY and $DAYTONA_REGION.
//
// A driver that does not report Capabilities.Commit (ADR 26-11-03-868) has
// no e2e-base: every VM is fresh, the cases that commit are skipped, and
// TestNoCommit checks that commit and --from refuse. The fake driver runs
// that way with $DISCO_VM_FAKE_NO_COMMIT set, and TestNoCommit runs it so on
// every fake run.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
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
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

var (
	binary string
	tg     target
)

// target is the driver the suite drives, and what its guest looks like.
type target struct {
	driver string
	// install is the arguments of the `disco-vm install` that makes
	// e2e-base, on a driver that installs; nil makes it a fresh VM.
	install []string
	// base is the driver's base ($DISCO_VM_BASE), which a fresh VM starts
	// from; empty is the driver's default.
	base string
	// dir is where the suite writes in the guest. The fake guest's is its
	// root, and a command there runs in it.
	dir string
	// root is a state root that outlives the run, for a driver whose install
	// is too slow to repeat.
	root string
	// slow says the install is too slow to repeat in every test, so root is
	// required.
	slow bool
	// lastingURL says a VM's URL outlives a stop (boxd's proxy, archil's
	// exposed port), so url answers while it is stopped, the same as while
	// it runs.
	lastingURL bool
	// noFrom says a VM made from a committed one does not say which (boxd
	// does not say which snapshot a machine was restored from), so ls and
	// inspect show no FROM.
	noFrom bool
}

// file is a guest path for the file API.
func (t target) file(p string) string {
	if t.dir == "" {
		return "/" + p
	}
	return t.dir + "/" + p
}

// cmd is the same path as a command in the guest sees it.
func (t target) cmd(p string) string {
	if t.dir == "" {
		return p
	}
	return t.dir + "/" + p
}

func targetFromEnv() target {
	switch driver := os.Getenv("DISCO_VM_DRIVER"); driver {
	case "", "fake":
		return target{driver: "fake", install: []string{}}
	case "vz":
		return target{
			driver:  "vz",
			install: []string{"--disk", "64GiB"},
			dir:     "/Users/Shared",
			root:    os.Getenv("DISCO_VM_E2E_ROOT"),
			slow:    true,
		}
	case "docker":
		image := os.Getenv("DISCO_VM_E2E_IMAGE")
		if image == "" {
			image = "debian:sid"
		}
		return target{
			driver: "docker",
			base:   image,
			dir:    "/srv",
			root:   os.Getenv("DISCO_VM_E2E_ROOT"),
		}
	case "libkrun":
		// A fresh VM of $DISCO_VM_LIBKRUN_BASE (a guest image's reference, a
		// directory of its artifacts, or "default", the driver's default);
		// the runtime is $DISCO_VM_KRUN_RUNTIME's, or the pinned one, pulled.
		base := os.Getenv("DISCO_VM_LIBKRUN_BASE")
		if base == "default" {
			base = ""
		}
		return target{
			driver: "libkrun",
			base:   base,
			dir:    "/var/tmp",
			root:   os.Getenv("DISCO_VM_E2E_ROOT"),
		}
	case "boxd":
		// Not /tmp: Ubuntu clears it at boot, and the suite reads its files
		// back after one.
		if os.Getenv("BOXD_API_KEY") == "" && os.Getenv("BOXD_TOKEN") == "" {
			fmt.Fprintln(os.Stderr, "e2e: driver boxd needs $BOXD_API_KEY or $BOXD_TOKEN, a key of the boxd account to run VMs in")
			os.Exit(2)
		}
		return target{
			driver:     "boxd",
			base:       os.Getenv("DISCO_VM_E2E_IMAGE"),
			dir:        "/srv",
			root:       os.Getenv("DISCO_VM_E2E_ROOT"),
			lastingURL: true,
			noFrom:     true,
		}
	case "archil":
		if os.Getenv("ARCHIL_API_KEY") == "" || os.Getenv("ARCHIL_REGION") == "" {
			fmt.Fprintln(os.Stderr, "e2e: driver archil needs $ARCHIL_API_KEY, a key of the Archil account to run VMs in, and $ARCHIL_REGION, such as aws-us-east-1")
			os.Exit(2)
		}
		image := os.Getenv("DISCO_VM_E2E_IMAGE")
		if image == "" {
			image = "debian:sid"
		}
		return target{
			driver:     "archil",
			base:       image,
			dir:        "/srv",
			root:       os.Getenv("DISCO_VM_E2E_ROOT"),
			lastingURL: true,
		}
	case "daytona":
		if os.Getenv("DAYTONA_API_KEY") == "" || os.Getenv("DAYTONA_REGION") == "" {
			fmt.Fprintln(os.Stderr, "e2e: driver daytona needs $DAYTONA_API_KEY, a key of the Daytona project to run VMs in, and $DAYTONA_REGION, such as us-east")
			os.Exit(2)
		}
		image := os.Getenv("DISCO_VM_E2E_IMAGE")
		if image == "" {
			image = "debian:sid"
		}
		return target{
			driver:     "daytona",
			base:       image,
			dir:        "/srv",
			root:       os.Getenv("DISCO_VM_E2E_ROOT"),
			lastingURL: true,
		}
	case "hcs":
		iso := os.Getenv("DISCO_VM_E2E_ISO")
		if iso == "" {
			fmt.Fprintln(os.Stderr, "e2e: driver hcs needs $DISCO_VM_E2E_ISO, a Windows ISO to install from")
			os.Exit(2)
		}
		return target{
			driver:  "hcs",
			install: []string{"--media", iso, "--edition", "Windows 11 Pro", "--disk", "64GiB"},
			dir:     "C:/Users/Public",
			root:    os.Getenv("DISCO_VM_E2E_ROOT"),
			slow:    true,
		}
	default:
		panic("e2e: no guest layout for driver " + driver)
	}
}

func TestMain(m *testing.M) {
	tg = targetFromEnv()
	if tg.slow && tg.root == "" {
		fmt.Fprintf(os.Stderr, "e2e: driver %s needs $DISCO_VM_E2E_ROOT, a state root that keeps its base install between runs\n", tg.driver)
		os.Exit(2)
	}
	// A prebuilt binary lets the suite run where there is no Go toolchain,
	// such as a cross-compiled test binary copied into a VM.
	if binary = os.Getenv("DISCO_VM_TEST_BINARY"); binary != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "disco-vm-e2e")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "disco-vm")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(context.Background(), "go", "build", "-o", binary, "../../cmd/disco-vm")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t    *testing.T
	root string
	// caps is what info reports the driver can do. Where it does not
	// commit, there is no e2e-base, and every VM is fresh.
	caps machine.Capabilities
	// extra is added to every command's environment.
	extra []string
	// stdin is every command's standard input; empty is none.
	stdin string
}

// poolEnv names the pool every command runs in, "e2e" by default. A
// driver whose provider is a service (docker) keeps everything there, not
// in the root, and the suite removes all of a pool's VMs,
// so it never runs in the pool of someone's own.
const poolEnv = "DISCO_VM_E2E_POOL"

// command is disco-vm with args, in the test's root, pool, and driver.
func (e env) command(args ...string) *exec.Cmd {
	// Not t.Context(): cleanups call run too, after that is canceled.
	cmd := exec.CommandContext(context.Background(), binary, args...)
	pool := os.Getenv(poolEnv)
	if pool == "" {
		pool = "e2e"
	}
	cmd.Env = append(os.Environ(), "DISCO_VM_ROOT="+e.root, "DISCO_VM_DRIVER="+tg.driver, "DISCO_VM_POOL="+pool)
	if tg.base != "" {
		cmd.Env = append(cmd.Env, "DISCO_VM_BASE="+tg.base)
	}
	cmd.Env = append(cmd.Env, e.extra...)
	return cmd
}

func (e env) run(args ...string) (string, int) {
	e.t.Helper()
	cmd := e.command(args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if e.stdin != "" {
		cmd.Stdin = strings.NewReader(e.stdin)
	}
	err := cmd.Run()
	code := 0
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		e.t.Fatalf("disco-vm %v: %v", args, err)
	}
	return out.String(), code
}

func (e env) ok(args ...string) string {
	e.t.Helper()
	out, code := e.run(args...)
	if code != 0 {
		e.t.Fatalf("disco-vm %s: exit %d\n%s", strings.Join(args, " "), code, out)
	}
	return out
}

func mustContain(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

// listed is each VM an ls table lists, by its name (the NAME column), to
// its line. A check on a VM looks it up by name: a substring of the table
// also matches another VM's ID or name (boxd gives a committed VM its
// snapshot's ID, snap_…).
func listed(ls string) map[string]string {
	vms := map[string]string{}
	lines := strings.Split(strings.TrimSpace(ls), "\n")
	for _, line := range lines[1:] {
		if f := strings.Fields(line); len(f) > 1 {
			vms[f[1]] = line
		}
	}
	return vms
}

// TestListed reads VMs by name, never by ID: boxd lists a committed VM by
// its snapshot's ID, snap_…, which no VM named snap is.
func TestListed(t *testing.T) {
	ls := `ID            NAME      FROM  OS     RELEASE  STATE    CREATED
snap_c9b9c27  e2e-base  -     linux  -        stopped  just now
`
	vms := listed(ls)
	if len(vms) != 1 || !strings.Contains(vms["e2e-base"], "stopped") {
		t.Fatalf("listed: %q", vms)
	}
	for _, name := range []string{"snap", "snap_c9b9c27", "NAME"} {
		if _, ok := vms[name]; ok {
			t.Fatalf("listed has %s: %q", name, vms)
		}
	}
	if len(listed("ID  NAME  FROM  OS  RELEASE  STATE  CREATED\n")) != 0 {
		t.Fatal("an empty table lists a VM")
	}
}

// mustList fails unless ls lists the VM name, its line holding each of
// words.
func mustList(t *testing.T, ls, name string, words ...string) {
	t.Helper()
	line, ok := listed(ls)[name]
	if !ok {
		t.Fatalf("no VM named %s is listed:\n%s", name, ls)
	}
	for _, w := range words {
		if !strings.Contains(line, w) {
			t.Fatalf("%s is listed without %q:\n%s", name, w, ls)
		}
	}
}

// mustNotList fails if ls lists a VM named any of names.
func mustNotList(t *testing.T, ls string, names ...string) {
	t.Helper()
	vms := listed(ls)
	for _, name := range names {
		if _, ok := vms[name]; ok {
			t.Fatalf("a VM named %s is listed:\n%s", name, ls)
		}
	}
}

// newEnv is a state root for one test, with extra in every command's
// environment, holding the committed VM e2e-base: a fresh one on the fake
// driver, and on a real driver the persistent one, where e2e-base is made
// once. On a driver that does not commit there is none.
func newEnv(t *testing.T, extra ...string) env {
	t.Helper()
	e := env{t: t, root: tg.root, extra: extra}
	if tg.root == "" {
		e.root = t.TempDir()
		if tg.driver != "fake" {
			// A real driver may hold VMs outside the state root (docker
			// images), which a root thrown away would leave behind.
			t.Cleanup(e.release)
		}
	} else {
		// Whatever a failed run left, newest first, since a VM created
		// from another may need its disk.
		e.run("rm", "-f", "dev", "dev2", "svc", "snap3", "snap2", "snap", "app-v1", "solo", "fenced", "vol-s", "vol-b", "vol-a", "up", "up-next")
	}
	e.caps = e.capabilities()
	if !e.caps.Commit {
		return e
	}
	if _, code := e.run("inspect", "e2e-base"); code != 0 {
		if tg.install != nil {
			e.ok(append([]string{"install", "e2e-base"}, tg.install...)...)
		} else {
			e.ok("run", "e2e-base")
			e.ok("stop", "e2e-base")
			e.ok("commit", "e2e-base")
		}
	}
	return e
}

// capabilities is the driver's, as info prints them last.
func (e env) capabilities() machine.Capabilities {
	e.t.Helper()
	out := e.ok("info")
	_, caps, ok := strings.Cut(out, "capabilities:")
	var c machine.Capabilities
	if !ok {
		e.t.Fatalf("info has no capabilities:\n%s", out)
	}
	if err := json.Unmarshal([]byte(caps), &c); err != nil {
		e.t.Fatalf("info's capabilities: %v\n%s", err, out)
	}
	return c
}

// base is the arguments that create a VM of the suite's start: --from
// e2e-base, or none, a fresh VM, on a driver that does not commit.
func (e env) base() []string {
	if !e.caps.Commit {
		return nil
	}
	return []string{"--from", "e2e-base"}
}

// release removes every VM in the state root, a VM created from another
// before that one.
func (e env) release() {
	for range 3 {
		var names []string
		for name := range listed(e.ok("ls", "-a")) {
			names = append(names, name)
		}
		if len(names) == 0 {
			return
		}
		e.run(append([]string{"rm", "-f"}, names...)...)
	}
}

// catArgv reads a guest file under the target's directory.
func catArgv(path string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/c", "type", strings.ReplaceAll(tg.cmd(path), "/", `\`)}
	}
	return []string{"cat", tg.cmd(path)}
}

// TestLifecycle shapes a VM and commits it as the app, then runs VMs of it,
// execs, copies both ways, stops, starts, and removes them. On a driver
// that does not commit, the VMs are fresh and nothing is shaped.
func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	if e.caps.Commit {
		mustList(t, e.ok("ls", "-a"), "e2e-base")
	}
	exitArgv := []string{"/bin/sh", "-c", "exit 7"}
	writeArgv := []string{"/bin/sh", "-c", "echo hi > " + tg.cmd("greeting.txt")}
	if runtime.GOOS == "windows" {
		exitArgv = []string{"cmd", "/c", "exit 7"}
		writeArgv = []string{"cmd", "/c", "echo hi> " + strings.ReplaceAll(tg.cmd("greeting.txt"), "/", `\`)}
	}

	// Shape a VM of the base, and commit it as the app.
	local := t.TempDir()
	if err := os.WriteFile(filepath.Join(local, "tool.txt"), []byte("tool v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var app []string
	if e.caps.Commit {
		e.ok(append([]string{"run", "app-v1"}, e.base()...)...)
		e.ok("cp", filepath.Join(local, "tool.txt"), "app-v1:"+tg.file("opt/app"))
		e.ok(append([]string{"exec", "app-v1"}, writeArgv...)...)
		e.ok("stop", "app-v1")
		e.ok("commit", "app-v1")
		ls := e.ok("ls", "-a")
		mustList(t, ls, "app-v1")
		mustList(t, ls, "e2e-base")
		app = []string{"--from", "app-v1"}
	}

	// Run a VM of it and look inside.
	e.ok(append([]string{"run", "dev"}, app...)...)
	mustList(t, e.ok("ls"), "dev", "running")
	// ps is ls by its older name.
	mustList(t, e.ok("ps"), "dev", "running")
	if e.caps.Commit {
		if !tg.noFrom {
			mustList(t, e.ok("ls"), "dev", "app-v1")
		}
		mustContain(t, e.ok(append([]string{"exec", "dev"}, catArgv("greeting.txt")...)...), "hi")
		mustContain(t, e.ok(append([]string{"exec", "dev"}, catArgv("opt/app/tool.txt")...)...), "tool v1")
	} else {
		e.ok("cp", filepath.Join(local, "tool.txt"), "dev:"+tg.file("opt/app"))
	}
	if _, code := e.run(append([]string{"exec", "dev"}, exitArgv...)...); code != 7 {
		t.Fatalf("exec exit code = %d, want 7", code)
	}
	mustContain(t, e.ok("inspect", "dev"), `"state": "running"`)
	if tg.driver == "fake" {
		mustContain(t, e.ok("inspect", "dev"), `"fake": true`)
		if e.caps.Commit {
			mustContain(t, e.ok("inspect", "dev"), `"from": "app-v1"`)
		}
	}
	if out, code := e.run("create", "dev3", "--from", ""); code == 0 || !strings.Contains(out, "leave it out for a fresh VM") {
		t.Fatalf("an empty --from (exit %d):\n%s", code, out)
	}
	if out, code := e.run("create", "dev3", "--from", "dev"); code == 0 || !strings.Contains(out, map[bool]string{true: "stop and commit it", false: "cannot create a VM from"}[e.caps.Commit]) {
		t.Fatalf("a VM created from a running one (exit %d):\n%s", code, out)
	}

	// Copy both ways.
	note := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(note, []byte("from host"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.ok("cp", note, "dev:"+tg.file("drop"))
	mustContain(t, e.ok(append([]string{"exec", "dev"}, catArgv("drop/note.txt")...)...), "from host")
	outDir := t.TempDir()
	e.ok("cp", "dev:"+tg.file("opt/app"), outDir)
	if data, err := os.ReadFile(filepath.Join(outDir, "app", "tool.txt")); err != nil || string(data) != "tool v1" {
		t.Fatalf("cp out: %q %v", data, err)
	}

	// A VM's writes are its own: a second VM of the same committed one does
	// not see them, and they survive the first's restart.
	e.ok(append([]string{"run", "dev2"}, app...)...)
	if _, code := e.run(append([]string{"exec", "dev2"}, catArgv("drop/note.txt")...)...); code == 0 {
		t.Fatal("a second VM saw the first one's write")
	}
	e.ok("stop", "dev")
	mustNotList(t, e.ok("ls"), "dev")
	mustList(t, e.ok("ls", "-a"), "dev", "stopped")
	e.ok("start", "dev")
	mustContain(t, e.ok(append([]string{"exec", "dev"}, catArgv("drop/note.txt")...)...), "from host")

	e.ok("rm", "-f", "dev", "dev2")
	if e.caps.Commit {
		e.ok("rm", "app-v1")
	}
	mustNotList(t, e.ok("ls", "-a"), "dev", "dev2", "app-v1")

	// run takes a name and nothing else; a command goes through exec.
	if _, code := e.run(append(append(append([]string{"run"}, e.base()...), "cmd"), catArgv("greeting.txt")...)...); code == 0 {
		t.Fatal("run took a command")
	}
	if _, code := e.run(append([]string{"run", "--rm"}, e.base()...)...); code == 0 {
		t.Fatal("run took --rm")
	}
}

// TestCommit freezes a stopped VM under its name and creates a VM from it,
// which is committed in turn: each keeps what was written before it, and
// the second outlives the first's removal. A driver whose second still
// needs the first's disk (hcs) refuses the removal until the second is gone.
func TestCommit(t *testing.T) {
	e := newEnv(t)
	if !e.caps.Commit {
		t.Skipf("%s does not commit (TestNoCommit)", tg.driver)
	}
	dir := t.TempDir()
	// write copies a file named name into the VM's snap directory.
	write := func(inst, name string) {
		t.Helper()
		local := filepath.Join(dir, name)
		if err := os.WriteFile(local, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		e.ok("cp", local, inst+":"+tg.file("snap"))
	}
	read := func(inst, name string) {
		t.Helper()
		mustContain(t, e.ok(append([]string{"exec", inst}, catArgv("snap/"+name)...)...), name)
	}

	e.ok("run", "snap", "--from", "e2e-base")
	write("snap", "first")
	if out, code := e.run("commit", "snap"); code == 0 || !strings.Contains(out, "stop it first") {
		t.Fatalf("a running VM was committed (exit %d):\n%s", code, out)
	}
	e.ok("stop", "snap")
	e.ok("commit", "snap")
	mustList(t, e.ok("ls", "-a"), "snap")
	// An install records the release its media resolved to, and every VM
	// made from it carries it (vm#6): ls shows it, and inspect gives it to
	// an embedder as the engine does. hcs resolves none from an ISO.
	if tg.install != nil && tg.driver != "hcs" {
		release := func(name string) machine.Release {
			t.Helper()
			var got struct {
				Release *machine.Release `json:"release"`
			}
			out := e.ok("inspect", name)
			if err := json.Unmarshal([]byte(out), &got); err != nil || got.Release == nil || got.Release.Version == "" || got.Release.Build == "" {
				t.Fatalf("%s's release: %v\n%s", name, err, out)
			}
			return *got.Release
		}
		base := release("e2e-base")
		if got := release("snap"); got != base {
			t.Fatalf("snap, made from e2e-base (%v), has release %v", base, got)
		}
		mustList(t, e.ok("ls", "-a"), "snap", base.String())
		t.Logf("e2e-base is %s %s", tg.driver, base)
	}
	if out, code := e.run("create", "snap", "--from", "e2e-base"); code == 0 || !strings.Contains(out, "already exists") {
		t.Fatalf("a VM named as a committed one (exit %d):\n%s", code, out)
	}

	e.ok("run", "snap2", "--from", "snap")
	read("snap2", "first")
	write("snap2", "second")
	e.ok("stop", "snap2")
	e.ok("commit", "snap2")

	// The first goes, or is kept for the second; either way the second's
	// VMs run with both writes.
	out, code := e.run("rm", "snap")
	kept := code != 0
	if kept && !strings.Contains(out, "still needs its disk") {
		t.Fatalf("rm snap: exit %d\n%s", code, out)
	}
	e.ok("run", "snap3", "--from", "snap2")
	read("snap3", "first")
	read("snap3", "second")

	e.ok("rm", "-f", "snap3")
	e.ok("rm", "snap2")
	if kept {
		e.ok("rm", "snap")
	}
	mustNotList(t, e.ok("ls", "-a"), "snap", "snap2", "snap3")
}

func TestInfo(t *testing.T) {
	e := env{t: t, root: t.TempDir()}
	info := e.ok("info")
	mustContain(t, info, "driver:   "+tg.driver, "check:    ok", "fake")
	if tg.driver == "fake" && strings.Contains(info, `"install": [`) {
		// A driver with no display refuses a window rather than ignoring
		// it, where it installs at all.
		out, code := e.run("install", "gui", "--gui")
		if code == 0 || !strings.Contains(out, "no display") {
			t.Fatalf("install --gui on the fake driver: exit %d\n%s", code, out)
		}
	}
}

// A key the driver issues runs the pool's machines from the command line,
// cannot issue another, and is refused once it is revoked. The fake driver is
// the one that issues keys and reads them from the environment.
func TestKeys(t *testing.T) {
	if tg.driver != "fake" {
		t.Skipf("%s issues no keys the suite can use", tg.driver)
	}
	e := newEnv(t)
	if out, code := e.run("key", "issue"); code == 0 || !strings.Contains(out, "ttl") {
		t.Fatalf("key issue with no --ttl: exit %d\n%s", code, out)
	}
	var key struct {
		Secret, ID, Name, Scope string
		Issued                  bool
		Expires                 time.Time
	}
	if err := json.Unmarshal([]byte(e.ok("key", "issue", "--name", "pool", "--ttl", "1h")), &key); err != nil {
		t.Fatal(err)
	}
	if !key.Issued || key.Secret == "" || key.Name != "pool" || key.Scope != "pool" || time.Until(key.Expires) > time.Hour {
		t.Fatalf("issued %+v", key)
	}
	keys := e.ok("key", "ls", "pool")
	mustContain(t, keys, key.ID, "pool", "pool")
	if strings.Contains(keys, key.Secret) {
		t.Fatal("key ls shows the secret")
	}

	keyed := env{t: t, root: e.root, caps: e.caps, extra: []string{"DISCO_VM_FAKE_KEY=" + key.Secret}}
	if e.caps.Commit {
		mustList(t, keyed.ok("ls", "-a"), "e2e-base")
	}
	keyed.ok(append([]string{"run", "solo"}, e.base()...)...)
	t.Cleanup(func() { e.run("rm", "-f", "solo") })
	mustList(t, keyed.ok("ls", "-a"), "solo")
	note := filepath.Join(t.TempDir(), "keyed.txt")
	if err := os.WriteFile(note, []byte("with a key"), 0o644); err != nil {
		t.Fatal(err)
	}
	keyed.ok("cp", note, "solo:"+tg.file("drop"))
	mustContain(t, keyed.ok(append([]string{"exec", "solo"}, catArgv("drop/keyed.txt")...)...), "with a key")
	if runtime.GOOS != "windows" {
		// Neither the shim nor the guest is handed the key.
		if out := keyed.ok("exec", "solo", "env"); strings.Contains(out, key.Secret) {
			t.Fatalf("the guest's environment holds the key:\n%s", out)
		}
	}
	keyed.ok("stop", "solo")
	if out, code := keyed.run("key", "issue", "--ttl", "1h"); code == 0 || !strings.Contains(out, "cannot issue") {
		t.Fatalf("an issued key issuing: exit %d\n%s", code, out)
	}
	keyed.ok("rm", "-f", "solo")

	e.ok("key", "revoke", key.ID)
	if out := e.ok("key", "ls", "--json"); strings.TrimSpace(out) != "[]" {
		t.Fatalf("key ls after revoking: %s", out)
	}
	if out, code := keyed.run("ps"); code == 0 || !strings.Contains(out, "refused") {
		t.Fatalf("a revoked key: exit %d\n%s", code, out)
	}
}

func TestDrivers(t *testing.T) {
	e := env{t: t, root: t.TempDir()}
	out := e.ok("drivers")
	mustContain(t, out, "DRIVER", "SELECTED", "boxd", "docker", "fake")
	if !driverSelected(out, tg.driver) {
		t.Fatalf("selected driver is not %s:\n%s", tg.driver, out)
	}

	// The command-line flag takes precedence over DISCO_VM_DRIVER, which the
	// harness sets to tg.driver, so the flag names a different driver.
	other := "docker"
	if tg.driver == other {
		other = "fake"
	}
	out = e.ok("--driver", other, "drivers")
	if !driverSelected(out, other) {
		t.Fatalf("--driver %s did not select %s:\n%s", other, other, out)
	}

	// An unknown driver is refused.
	if out, code := e.run("--driver", "nope", "drivers"); code == 0 || !strings.Contains(out, `no driver "nope"`) {
		t.Fatalf("--driver nope: exit %d\n%s", code, out)
	}
}

// TestDriverConfig configures the fake driver, on every target: --help=DRIVER
// lists its fields; a field's flag, its environment variable, and
// --driver-config each reach the driver; a flag beats the variable; a
// configuration the driver does not take, another driver's flag, and a flag
// beside --driver-config are refused before anything is made; and a VM's
// shim is given the configuration of the command that started it.
func TestDriverConfig(t *testing.T) {
	// Empty is unset: the suite may run with the fake driver's variables set
	// (task test's second run sets DISCO_VM_FAKE_NO_COMMIT).
	unset := []string{"DISCO_VM_FAKE_NO_COMMIT=", "DISCO_VM_FAKE_NO_PAUSE=", "DISCO_VM_AGENT=", "DISCO_VM_FAKE_MAX_RUNNING=", "BOXD_REGION=", "ARCHIL_REGION="}
	e := env{t: t, root: t.TempDir(), extra: unset}
	fake := func(args ...string) []string { return append([]string{"--driver", "fake"}, args...) }

	help := e.ok("--help=fake")
	mustContain(t, help, "The fake driver", "--fake-no-commit", "key: noCommit", "env: $DISCO_VM_FAKE_NO_COMMIT", "default: false",
		"--fake-agent string", "privileged", "Base ($DISCO_VM_BASE", "default: scratch", "--driver-config")
	mustContain(t, e.ok("run", "--help=fake"), "--fake-no-commit")
	mustContain(t, e.ok("--help"), "--help=DRIVER")
	if strings.Contains(e.ok("--help"), "--fake-no-commit") {
		t.Fatal("a driver's flags are in every command's help")
	}
	mustContain(t, e.ok("drivers"), "Guests as disco-vm agent processes")
	if out, _ := e.run("--help=nope"); !strings.Contains(out, `no driver "nope"`) {
		t.Fatalf("--help=nope:\n%s", out)
	}

	config := filepath.Join(t.TempDir(), "fake.json")
	if err := os.WriteFile(config, []byte(`{"noCommit": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		fake("--fake-no-commit", "info"),
		fake("--driver-config", `{"noCommit":true}`, "info"),
		fake("--driver-config", "@"+config, "info"),
	} {
		out := e.ok(args...)
		mustContain(t, out, `"commit": false`, `config:   {"noCommit":true,"noLoopback":false,"noPause":false}`)
		if strings.Contains(out, "warning") {
			t.Fatalf("disco-vm %s warned of nothing set:\n%s", strings.Join(args, " "), out)
		}
	}
	withEnv := e
	withEnv.extra = append(slices.Clone(unset), "DISCO_VM_FAKE_NO_COMMIT=1")
	mustContain(t, withEnv.ok(fake("info")...), `"commit": false`)
	mustContain(t, withEnv.ok(fake("--fake-no-commit=false", "info")...), `"commit": true`)
	mustContain(t, e.ok(fake("info")...), `"commit": true`, `config:   {"noCommit":false,"noLoopback":false,"noPause":false}`)
	// A whole configuration reads no variable, and names one it ignores
	// that says otherwise, never with its value.
	mustContain(t, withEnv.ok(fake("--driver-config", "{}", "info")...), `"commit": true`,
		"warning: $DISCO_VM_FAKE_NO_COMMIT is set and not read")

	// @FILE is read at most 1 MiB, and no error quotes it.
	const secret = "s3cr3t-in-a-file"
	notJSON := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(notJSON, []byte("-----BEGIN "+secret+"-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(t.TempDir(), "big.json")
	if err := os.WriteFile(big, []byte(`{"agent":"/`+strings.Repeat("a", 1<<20)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{notJSON: "not JSON", big: "is over 1048576 bytes"} {
		out, code := e.run(fake("--driver-config", "@"+file, "ls")...)
		if code == 0 || !strings.Contains(out, want) || strings.Contains(out, secret) {
			t.Errorf("--driver-config @%s: exit %d, want %q and nothing of the file:\n%s", filepath.Base(file), code, want, out)
		}
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{fake("--driver-config", `{"noComit":true}`, "ls"), `unknown field "noComit" (the driver takes agent, noCommit, noPause, maxRunning, noLoopback)`},
		{fake("--driver-config", `{"noCommit":"yes"}`, "ls"), "noCommit: not a bool"},
		{fake("--fake-agent", "disco-vm", "ls"), "agent: not an absolute path"},
		{fake("--driver-config", `not json`, "ls"), "not JSON"},
		{fake("--fake-no-commit=maybe", "ls"), "noCommit"},
		{fake("--docker-host", "unix:///x", "ls"), "--docker-host configures the docker driver, and the driver is fake"},
		{fake("--driver-config", "{}", "--fake-no-commit", "ls"), "--driver-config cannot be combined with --fake-no-commit"},
		{[]string{"--driver", "docker", "--docker-host", "ssh://h", "ls"}, "host: only unix:// and tcp://"},
		{[]string{"--driver", "boxd", "--boxd-region", "fra", "--boxd-token-url", "http://example.com/t", "ls"}, "tokenUrl: a URL the key is sent to is https"},
		{[]string{"--driver", "boxd", "ls"}, "fra, the home region, is where a pool made before it was required keeps its VMs"},
		{[]string{"--driver", "archil", "ls"}, "aws-us-east-1 is where a pool made before it was required keeps its VMs"},
	} {
		if out, code := e.run(c.args...); code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("disco-vm %s: exit %d, want %q:\n%s", strings.Join(c.args, " "), code, c.want, out)
		}
	}

	// A secret is written, never read back: its variables are named, and
	// its value is nowhere a command prints, nor taken in a configuration.
	const key = "bxd_written-never-read"
	keyed := e
	keyed.extra = append(slices.Clone(unset), "BOXD_API_KEY="+key)
	for _, args := range [][]string{
		{"--help=boxd"},
		{"drivers"},
		{"--driver", "boxd", "--driver-config", `{"apiKey":"` + key + `"}`, "ls"},
		{"--driver", "boxd", "--driver-config", `{"region":"New York"}`, "ls"},
	} {
		out, _ := keyed.run(args...)
		if strings.Contains(out, key) {
			t.Errorf("disco-vm %s printed the key:\n%s", strings.Join(args, " "), out)
		}
	}
	mustContain(t, keyed.ok("--help=boxd"), "Key (secret; $BOXD_API_KEY or $BOXD_TOKEN)")
	if out, code := keyed.run("--driver", "boxd", "--driver-config", `{"apiKey":"`+key+`"}`, "ls"); code == 0 || !strings.Contains(out, "apiKey is a secret") {
		t.Errorf("a key in the configuration: exit %d\n%s", code, out)
	}

	// Only a boot runs the agent, and a started VM boots in its shim: a
	// missing one fails the start only if the shim was given it.
	missing := filepath.Join(t.TempDir(), "no-agent")
	t.Cleanup(func() { e.run(fake("rm", "-f", "vm")...) })
	if out, code := e.run(fake("--fake-agent", missing, "run", "vm")...); code == 0 || !strings.Contains(out, missing) {
		t.Fatalf("a VM started with a missing agent: exit %d\n%s", code, out)
	}
	e.run(fake("rm", "-f", "vm")...)
	e.ok(fake("--fake-no-commit", "run", "vm")...)

	// The shim was given the configuration in a file of the VM's, readable
	// by its owner alone, and nothing of it on its command line.
	files, err := filepath.Glob(filepath.Join(e.root, "instances", "*", "driver-config.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the shim's configuration files: %v, %v", files, err)
	}
	if data, err := os.ReadFile(files[0]); err != nil || string(data) != `{"noCommit":true}` {
		t.Fatalf("the shim's configuration: %q, %v", data, err)
	}
	if runtime.GOOS == "linux" {
		var state struct {
			PID int `json:"pid"`
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(files[0]), "shim.json"))
		if err == nil {
			err = json.Unmarshal(data, &state)
		}
		if err != nil {
			t.Fatal(err)
		}
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", state.PID))
		if err != nil {
			t.Fatal(err)
		}
		args := strings.ReplaceAll(string(cmdline), "\x00", " ")
		if !strings.Contains(args, "--driver-config @"+files[0]) || strings.Contains(args, "noCommit") {
			t.Fatalf("the shim's command line: %s", args)
		}
	}
}

func driverSelected(out, name string) bool {
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == name && fields[1] == "*" {
			return true
		}
	}
	return false
}

// Every instance has one service. Its URLs are served while it runs, or, on
// a driver whose URL outlives a stop (boxd), are the same whether it runs or
// not; and the guest finds where to listen in its service file. On the fake
// driver the guest is a host process, so the service is this test's server.
// The ingress URL is where this caller reaches it, and the pool URL where
// its peers do (ADR 26-11-14-610).
func TestURL(t *testing.T) {
	e := newEnv(t)
	e.ok(append([]string{"create", "svc"}, e.base()...)...)
	t.Cleanup(func() { e.run("rm", "-f", "svc") })
	for _, args := range [][]string{{"url", "--scope", "public", "svc"}, {"url", "--private", "svc"}} {
		if out, code := e.run(args...); code == 0 {
			t.Fatalf("%s: exit 0, want refused\n%s", strings.Join(args, " "), out)
		}
	}
	if e.caps.URLs.Ingress == machine.URLNever && e.caps.URLs.Pool == machine.URLNever {
		// A driver that gives no URL in either scope
		// refuses url, stopped or running, saying so.
		for _, running := range []bool{false, true} {
			if running {
				e.ok("start", "svc")
			}
			for _, scope := range machine.URLScopes {
				if out, code := e.run("url", "--scope", string(scope), "svc"); code == 0 || !strings.Contains(out, "gives none") {
					t.Fatalf("url --scope %s svc on %s (running %v): exit %d, want refused\n%s", scope, tg.driver, running, code, out)
				}
			}
		}
		t.Skip("the driver gives no URL")
	}
	// stopped is what url --scope SCOPE answers while svc is stopped, on a
	// driver whose URL outlives a stop.
	stopped := map[machine.URLScope]string{}
	for _, scope := range machine.URLScopes {
		args := []string{"url", "--scope", string(scope), "svc"}
		out, code := e.run(args...)
		switch {
		case tg.lastingURL && (code != 0 || !strings.HasPrefix(out, "http")):
			t.Fatalf("%s of a stopped instance on %s: exit %d, want its URL\n%s", strings.Join(args, " "), tg.driver, code, out)
		case tg.lastingURL:
			stopped[scope] = strings.TrimSpace(out)
		case code == 0 || !strings.Contains(out, "not running"):
			t.Fatalf("%s of a stopped instance: exit %d\n%s", strings.Join(args, " "), code, out)
		}
	}
	if tg.lastingURL && !strings.HasPrefix(stopped[machine.URLIngress], "https://") {
		t.Fatalf("url svc of a stopped instance on %s = %q, want https", tg.driver, stopped[machine.URLIngress])
	}
	e.ok("start", "svc")
	// A guest port is reached through the instance's shim: the agent's,
	// whose health an HTTP request reads. A driver that reaches no guest
	// port (docker, boxd) refuses it.
	asking := e
	asking.stdin = "GET /v1/health HTTP/1.0\r\nHost: guest\r\n\r\n"
	answer, code := asking.run("dial", "svc", strconv.FormatUint(uint64(guest.AgentPort), 10))
	if !e.caps.Ports {
		if code == 0 || !strings.Contains(answer, "not supported") {
			t.Fatalf("dial svc on %s: exit %d\n%s", tg.driver, code, answer)
		}
	} else if code != 0 || !strings.Contains(answer, " 200 ") {
		t.Fatalf("dial svc %d: exit %d\n%s", guest.AgentPort, code, answer)
	}
	// The ingress URL: boxd's, archil's, or daytona's lasting HTTPS URL; a loopback port fake's
	// shim serves, or the Docker daemon publishes; or, on vz, libkrun, and
	// hcs, an owner-only socket the shim serves.
	url := strings.TrimSpace(e.ok("url", "svc"))
	if scoped := strings.TrimSpace(e.ok("url", "--scope", "ingress", "svc")); scoped != url {
		t.Fatalf("url --scope ingress svc = %q, and url svc %q", scoped, url)
	}
	switch tg.driver {
	case "boxd", "archil", "daytona":
		if url != stopped[machine.URLIngress] {
			t.Fatalf("url svc = %q running, and %q stopped", url, stopped[machine.URLIngress])
		}
	case "fake", "docker":
		if !strings.HasPrefix(url, "http://127.0.0.1:") {
			t.Fatalf("url svc = %q", url)
		}
	case "hcs":
		if !strings.HasPrefix(url, "npipe:////./pipe/") {
			t.Fatalf("url svc = %q, want a named pipe", url)
		}
	default:
		if !strings.HasPrefix(url, "unix:///") {
			t.Fatalf("url svc = %q, want a Unix socket", url)
		}
	}
	// A container's peers dial its address on its network; a boxd machine
	// on no network, or an archil sandbox, is reached by its peers at its
	// ingress URL, a fake
	// guest's share its loopback, and a vz, libkrun, or hcs guest's reach it
	// through the shims, at its socket.
	pool, code := e.run("url", "--scope", "pool", "svc")
	pool = strings.TrimSpace(pool)
	if tg.lastingURL && pool != stopped[machine.URLPool] {
		t.Fatalf("url --scope pool svc = %q running, and %q stopped", pool, stopped[machine.URLPool])
	}
	switch tg.driver {
	case "docker":
		if code != 0 || !strings.HasPrefix(pool, "http://") || !strings.HasSuffix(pool, ":7302") || pool == url {
			t.Fatalf("url --scope pool svc = %q, exit %d; want the container's address at 7302", pool, code)
		}
	default:
		if code != 0 || pool != url {
			t.Fatalf("url --scope pool svc = %q, exit %d; want the ingress URL, %s", pool, code, url)
		}
	}

	var guestOS struct {
		OS string `json:"guestOS"`
	}
	if err := json.Unmarshal([]byte(e.ok("inspect", "svc")), &guestOS); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	e.ok("cp", "svc:"+guest.ServiceFile(guestOS.OS), outDir)
	data, err := os.ReadFile(filepath.Join(outDir, "service"))
	if err != nil {
		t.Fatal(err)
	}
	address := strings.TrimSpace(string(data))
	want := map[string]string{"vz": "vsock:7302", "hcs": "vsock:7302", "docker": "tcp:0.0.0.0:7302", "boxd": "tcp:0.0.0.0:7302", "archil": "tcp:0.0.0.0:7302", "daytona": "tcp:0.0.0.0:7302"}[tg.driver]
	if want != "" && address != want {
		t.Fatalf("service file says %q, want %q", address, want)
	}
	switch {
	case tg.driver == "fake":
		l, err := guest.Listen(address)
		if err != nil {
			t.Fatalf("listen on the service file's %q: %v", address, err)
		}
		server := &http.Server{
			Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, greeting) }),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() { _ = server.Serve(l) }()
		t.Cleanup(func() { _ = server.Close() })
		if got, err := get(t.Context(), url, ""); err != nil || got != greeting {
			t.Fatalf("GET %s: %q, %v", url, got, err)
		}
	case guestOS.OS == string(machine.Linux) && strings.HasPrefix(url, "http") && e.serveInGuest("svc"):
		// A server in the guest, listening where the service file says,
		// answers at the ingress URL, with the credential the driver
		// mints where its URLs answer only one, and refuses a request
		// without it (archil).
		credential := ""
		if e.caps.URLs.Credential {
			lines := strings.Split(strings.TrimSpace(e.ok("url", "--credential", "svc")), "\n")
			if len(lines) != 3 || lines[0] != url || !strings.Contains(lines[1], ": ") {
				t.Fatalf("url --credential svc printed %q", lines)
			}
			credential = lines[1]
			if _, err := get(t.Context(), url, ""); err == nil || !strings.Contains(err.Error(), "401") {
				t.Fatalf("GET %s with no credential: %v, want 401", url, err)
			}
		}
		var got string
		for deadline := time.Now().Add(2 * time.Minute); got != greeting && time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			got, err = get(t.Context(), url, credential)
		}
		if got != greeting {
			t.Fatalf("GET %s of the guest's server: %q, %v", url, got, err)
		}
	}
	e.ok("rm", "-f", "svc")
}

// greeting is what the service in TestURL answers.
const greeting = "hello from the service"

// get is the body a GET of url answers with 200.
// get is the body of a GET of url, refused unless it answers 200. A
// credential, "HEADER: TOKEN" as url --credential prints it, is sent where it
// is not empty.
func get(ctx context.Context, url, credential string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	if header, token, ok := strings.Cut(credential, ": "); ok {
		req.Header.Set(header, token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s", resp.Status)
	}
	return string(body), err
}

// serveInGuest builds testdata/guestserver for a Linux guest's architecture,
// copies it in, and runs it through an exec held open until the test ends:
// not detached in the guest, since a provider may end what an exec started
// once it exits (Archil does). Where there is no Go toolchain or no source
// to build it from (a prebuilt test binary run elsewhere), it starts nothing,
// says so, and reports false.
func (e env) serveInGuest(inst string) bool {
	e.t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		e.t.Logf("no Go toolchain to build the guest's server, so nothing checks it answers at the URL: %v", err)
		return false
	}
	if _, err := os.Stat("testdata/guestserver/main.go"); err != nil {
		e.t.Logf("no source to build the guest's server, so nothing checks it answers at the URL: %v", err)
		return false
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[strings.TrimSpace(e.ok("exec", inst, "uname", "-m"))]
	if arch == "" {
		e.t.Fatal("the guest's architecture is not one the server is built for")
	}
	dir := e.t.TempDir()
	build := exec.CommandContext(e.t.Context(), "go", "build", "-o", filepath.Join(dir, "guestserver"), "./testdata/guestserver") //nolint:gosec // G204: the test's own build of its own program
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		e.t.Fatalf("build the guest's server: %v\n%s", err, out)
	}
	e.ok("cp", filepath.Join(dir, "guestserver"), inst+":"+tg.file("bin"))
	server := e.command("exec", inst, tg.cmd("bin/guestserver"))
	var out bytes.Buffer
	server.Stdout, server.Stderr = &out, &out
	if err := server.Start(); err != nil {
		e.t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = server.Wait(); close(exited) }()
	e.t.Cleanup(func() {
		_ = server.Process.Kill()
		<-exited
	})
	select {
	case <-exited:
		e.t.Fatalf("the guest's server exited:\n%s", out.String())
	case <-time.After(time.Second):
	}
	return true
}

// TestEgress: none takes no other entry beside it; a fence the driver holds
// makes a VM that inspect reports fenced as asked (vz and libkrun hold none
// alone, as an instance with no network device; boxd holds none and a list),
// and one it does not hold is refused and makes nothing.
func TestEgress(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { e.run("rm", "-f", "fenced") })
	fenced := append([]string{"create", "fenced"}, e.base()...)
	if out, code := e.run(append(fenced, "--egress", "none,example.com")...); code == 0 || !strings.Contains(out, "takes no other entry") {
		t.Fatalf("create --egress none,example.com: exit %d\n%s", code, out)
	}
	for _, empty := range [][]string{{"--egress", ""}, {"--egress", "", "--egress", "example.com"}, {"--egress", "example.com,"}} {
		args := append(slices.Clone(fenced), empty...)
		if out, code := e.run(args...); code == 0 || !strings.Contains(out, "no empty entry") {
			t.Fatalf("create %q: exit %d\n%s", empty, code, out)
		}
	}
	if out, code := e.run(append(slices.Clone(fenced), "--close-dns")...); code == 0 || !strings.Contains(out, "needs --egress") {
		t.Fatalf("create --close-dns with no --egress: exit %d\n%s", code, out)
	}
	for _, c := range []struct {
		flags    []string
		fence    machine.EgressFence
		allow    []string
		closeDNS bool
	}{
		{[]string{"--egress", "example.com"}, machine.EgressAllow, []string{"example.com"}, false},
		{[]string{"--egress", "example.com", "--close-dns"}, machine.EgressCloseDNS, []string{"example.com"}, true},
		{[]string{"--egress", "none"}, machine.EgressNone, nil, false},
	} {
		out, code := e.run(append(slices.Clone(fenced), c.flags...)...)
		if !slices.Contains(e.caps.Egress, c.fence) {
			if code == 0 || !strings.Contains(out, "cannot") {
				t.Fatalf("create %q on %s: exit %d\n%s", c.flags, tg.driver, code, out)
			}
			if out, code := e.run("inspect", "fenced"); code == 0 {
				t.Fatalf("a refused create made an instance:\n%s", out)
			}
			continue
		}
		if code != 0 {
			t.Fatalf("create %q on %s: exit %d\n%s", c.flags, tg.driver, code, out)
		}
		var inspected struct {
			Egress *machine.Egress `json:"egress"`
		}
		if err := json.Unmarshal([]byte(e.ok("inspect", "fenced")), &inspected); err != nil || inspected.Egress == nil || !slices.Equal(inspected.Egress.Allow, c.allow) || (c.closeDNS && !inspected.Egress.CloseDNS) {
			t.Fatalf("inspect of an instance fenced to %q reports %+v, %v", c.flags, inspected.Egress, err)
		}
		e.ok("rm", "fenced")
	}
}

// TestVolumes gives instances the volumes the driver attaches, a data volume
// and a cache volume: the data is kept across a stop and never in a
// committed VM; a cache saved from a stopped instance, and not a running
// one, is what the next instance of its key starts from; a second save from
// it is refused once the key has moved, unless forced; and a key removed
// lists no more. A volume the driver does not attach is refused.
func TestVolumes(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() {
		e.run("rm", "-f", "vol-s", "vol-b", "vol-a")
		e.run("cache", "rm", "e2e-cache")
	})
	hasData, hasCache := e.caps.Attaches(machine.VolumeData), e.caps.Attaches(machine.VolumeCache)
	for _, c := range []struct {
		attached bool
		flags    []string
	}{{hasData, []string{"--data", "1GiB"}}, {hasCache, []string{"--cache", "e2e-cache"}}} {
		if c.attached {
			continue
		}
		args := append(append([]string{"create", "vol-a"}, e.base()...), c.flags...)
		if out, code := e.run(args...); code == 0 || !strings.Contains(out, "cannot attach") {
			t.Fatalf("create %q on %s: exit %d\n%s", c.flags, tg.driver, code, out)
		}
	}
	if !hasData && !hasCache {
		return
	}
	guestOS := map[string]machine.OS{"fake": machine.OS(runtime.GOOS), "docker": machine.Linux, "libkrun": machine.Linux, "vz": machine.Darwin, "hcs": machine.Windows, "boxd": machine.Linux, "archil": machine.Linux}[tg.driver]
	data, cache := machine.VolumePath(guestOS, machine.VolumeData), machine.VolumePath(guestOS, machine.VolumeCache)
	if hasCache {
		if out, code := e.run(append(append([]string{"create", "vol-a"}, e.base()...), "--cache-size", "1GiB")...); code == 0 || !strings.Contains(out, "needs --cache") {
			t.Fatalf("create --cache-size with no --cache: exit %d\n%s", code, out)
		}
	}
	local := t.TempDir()
	note := filepath.Join(local, "note.txt")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(note, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(inst, path string) string {
		t.Helper()
		out := t.TempDir()
		e.ok("cp", inst+":"+path+"/note.txt", out)
		got, err := os.ReadFile(filepath.Join(out, "note.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}

	volumes := []string{}
	if hasData {
		volumes = append(volumes, "--data", "1GiB")
	}
	if hasCache {
		volumes = append(volumes, "--cache", "e2e-cache")
	}
	e.ok(append(append([]string{"run", "vol-a"}, e.base()...), volumes...)...)
	if hasData {
		write("data")
		e.ok("cp", note, "vol-a:"+data)
	}
	if hasCache {
		write("cache a")
		e.ok("cp", note, "vol-a:"+cache)
		if out, code := e.run("cache", "save", "vol-a"); code == 0 || !strings.Contains(out, "stop it first") {
			t.Fatalf("cache save of a running instance: exit %d\n%s", code, out)
		}
	}
	e.ok("stop", "vol-a")
	e.ok("start", "vol-a")
	if hasData {
		if got := read("vol-a", data); got != "data" {
			t.Fatalf("the data volume reads %q after a stop and a start", got)
		}
	}
	e.ok("stop", "vol-a")
	if hasCache {
		gen := strings.TrimSpace(e.ok("cache", "save", "vol-a"))
		mustContain(t, e.ok("cache", "ls"), "e2e-cache", gen)
		if out, code := e.run("cache", "save", "vol-a"); code == 0 || !strings.Contains(out, "--force") {
			t.Fatalf("a second guarded save: exit %d\n%s", code, out)
		}

		e.ok(append(append([]string{"run", "vol-b"}, e.base()...), "--cache", "e2e-cache")...)
		if got := read("vol-b", cache); got != "cache a" {
			t.Fatalf("an instance of the saved key reads %q", got)
		}
		var inspected struct {
			Cache *machine.CacheVolume `json:"cache"`
		}
		if err := json.Unmarshal([]byte(e.ok("inspect", "vol-b")), &inspected); err != nil || inspected.Cache == nil || inspected.Cache.Generation != gen {
			t.Fatalf("inspect vol-b: cache %+v, %v; want generation %s", inspected.Cache, err, gen)
		}
		write("cache b")
		e.ok("cp", note, "vol-b:"+cache)
		e.ok("stop", "vol-b")
		forced := strings.TrimSpace(e.ok("cache", "save", "--force", "vol-a"))
		mustContain(t, e.ok("cache", "ls"), forced)
	}

	if e.caps.Commit && hasData {
		e.ok("commit", "vol-a")
		e.ok("run", "vol-s", "--from", "vol-a", "--data", "0")
		if out, code := e.run("cp", "vol-s:"+data+"/note.txt", t.TempDir()); code == 0 {
			t.Fatalf("a committed VM carried its data volume:\n%s", out)
		}
	}
	if hasCache {
		e.ok("cache", "rm", "e2e-cache")
		if out := e.ok("cache", "ls"); strings.Contains(out, "e2e-cache") {
			t.Fatalf("a removed key is listed:\n%s", out)
		}
	}
}

// TestUpgrade gives a stopped VM a new root, the root of another committed
// VM, or a fresh one on a driver that does not commit: it keeps its name,
// its data volume, and its cache clone where the driver attaches one, and
// loses what it wrote to its old root. It is refused while the VM runs; from
// a VM there is not, or from any where the driver does not commit; and on a
// driver that attaches no data volume.
func TestUpgrade(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() {
		e.run("rm", "-f", "up", "up-next")
		e.run("cache", "rm", "e2e-up")
	})
	if !e.caps.Attaches(machine.VolumeData) {
		e.ok(append([]string{"create", "up"}, e.base()...)...)
		if out, code := e.run("upgrade", "up"); code == 0 || !strings.Contains(out, "attaches no data volume") {
			t.Fatalf("upgrade on %s: exit %d\n%s", tg.driver, code, out)
		}
		return
	}
	hasCache := e.caps.Attaches(machine.VolumeCache)
	guestOS := map[string]machine.OS{"fake": machine.OS(runtime.GOOS), "docker": machine.Linux, "archil": machine.Linux}[tg.driver]
	data, cache := machine.VolumePath(guestOS, machine.VolumeData), machine.VolumePath(guestOS, machine.VolumeCache)
	local := t.TempDir()
	put := func(inst, dir, name, content string) {
		t.Helper()
		file := filepath.Join(local, name)
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		e.ok("cp", file, inst+":"+dir)
	}
	read := func(inst, path string) (string, bool) {
		t.Helper()
		out := t.TempDir()
		if _, code := e.run("cp", inst+":"+path, out); code != 0 {
			return "", false
		}
		got, err := os.ReadFile(filepath.Join(out, filepath.Base(path)))
		if err != nil {
			t.Fatal(err)
		}
		return string(got), true
	}
	root := strings.TrimSuffix(tg.file("x"), "/x")

	// to is the upgrade's --from: a committed VM with a file of its own in
	// its root, or none, a fresh root, on a driver that does not commit.
	var to []string
	from := ""
	if e.caps.Commit {
		e.ok(append([]string{"run", "up-next"}, e.base()...)...)
		put("up-next", root, "next.txt", "next")
		e.ok("stop", "up-next")
		e.ok("commit", "up-next")
		to, from = []string{"--from", "up-next"}, "up-next"
	}

	volumes := []string{"--data", "1GiB"}
	if hasCache {
		volumes = append(volumes, "--cache", "e2e-up")
	}
	e.ok(append(append([]string{"run", "up"}, volumes...), e.base()...)...)
	put("up", data, "data.txt", "data")
	if hasCache {
		put("up", cache, "cache.txt", "cache")
	}
	put("up", root, "old.txt", "old")
	if out, code := e.run(append([]string{"upgrade", "up"}, to...)...); code == 0 || !strings.Contains(out, "stop it") {
		t.Fatalf("upgrade of a running VM: exit %d\n%s", code, out)
	}
	e.ok("stop", "up")
	refused := map[bool]string{true: "not found", false: "cannot give a VM the root of a committed one"}[e.caps.Commit]
	if out, code := e.run("upgrade", "up", "--from", "nothing"); code == 0 || !strings.Contains(out, refused) {
		t.Fatalf("upgrade from no VM: exit %d\n%s", code, out)
	}
	if out := strings.TrimSpace(e.ok(append([]string{"upgrade", "up"}, to...)...)); out != "up" {
		t.Fatalf("upgrade printed %q", out)
	}
	var inspected struct {
		From  string               `json:"from"`
		Data  *machine.DataVolume  `json:"data"`
		Cache *machine.CacheVolume `json:"cache"`
	}
	if tg.noFrom {
		from = ""
	}
	if err := json.Unmarshal([]byte(e.ok("inspect", "up")), &inspected); err != nil || inspected.From != from || inspected.Data == nil || hasCache && (inspected.Cache == nil || inspected.Cache.Key != "e2e-up") {
		t.Fatalf("inspect up: %+v, %v", inspected, err)
	}
	e.ok("start", "up")
	wants := map[string]string{data + "/data.txt": "data"}
	if hasCache {
		wants[cache+"/cache.txt"] = "cache"
	}
	if e.caps.Commit {
		wants[root+"/next.txt"] = "next"
	}
	for path, want := range wants {
		if got, ok := read("up", path); got != want {
			t.Errorf("the upgraded VM reads %q (found %v) from %s, want %q", got, ok, path, want)
		}
	}
	if _, ok := read("up", root+"/old.txt"); ok {
		t.Error("the upgraded VM kept what it wrote to its old root")
	}
	if n := strings.Count(e.ok("ls", "-a"), " up "); n != 1 {
		t.Errorf("the upgraded VM is listed %d times:\n%s", n, e.ok("ls", "-a"))
	}
	e.ok("rm", "-f", "up")
}

// TestFresh makes a fresh VM from the driver's base, which is the driver's
// configuration ($DISCO_VM_BASE), and commits it; a VM created from it
// starts from the same base.
func TestFresh(t *testing.T) {
	if tg.driver != "fake" {
		t.Skip("only the fake driver's base writes a marker the test reads")
	}
	e := newEnv(t)
	e.extra = []string{"DISCO_VM_BASE=stock"}
	e.ok("run", "b")
	mustContain(t, e.ok(append([]string{"exec", "b"}, catArgv(".disco-vm-install")...)...), "base=stock")
	e.ok("stop", "b")
	if !e.caps.Commit {
		e.ok("rm", "b")
		return
	}
	e.ok("commit", "b")
	e.ok("run", "b2", "--from", "b")
	mustContain(t, e.ok(append([]string{"exec", "b2"}, catArgv(".disco-vm-install")...)...), "base=stock")
	e.ok("rm", "-f", "b2", "b")
}

// TestInterruptedInstall kills an install midway, as a crash or a closed
// terminal would, and finds it listed with -a as an interrupted install,
// refused a start, and removed by rm, its directory and name with it.
func TestInterruptedInstall(t *testing.T) {
	if tg.driver != "fake" {
		t.Skip("only the fake driver's install waits to be killed")
	}
	e := newEnv(t)
	if !e.caps.Installs(machine.OS(runtime.GOOS)) {
		t.Skip("this fake installs nothing")
	}
	var out bytes.Buffer
	install := e.command("install", "cut", "--media", "hang")
	install.Stdout, install.Stderr = &out, &out
	if err := install.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- install.Wait() }()
	var record string
	for deadline := time.Now().Add(time.Minute); record == ""; {
		select {
		case err := <-exited:
			t.Fatalf("the install ended before it was killed: %v\n%s", err, out.String())
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = install.Process.Kill()
			<-exited
			t.Fatalf("the install wrote no installing.json in a minute:\n%s", out.String())
		}
		found, _ := filepath.Glob(filepath.Join(e.root, "instances", "*", "installing.json"))
		if len(found) == 1 {
			record = found[0]
		}
	}
	if err := install.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-exited

	mustList(t, e.ok("ls", "-a"), "cut", "interrupted install")
	if out, code := e.run("start", "cut"); code == 0 || !strings.Contains(out, "interrupted") {
		t.Fatalf("start of an interrupted install: exit %d, want it refused as interrupted\n%s", code, out)
	}
	e.ok("rm", "cut")
	if _, err := os.Stat(filepath.Dir(record)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the install's directory after rm: %v, want it gone", err)
	}
	mustNotList(t, e.ok("ls", "-a"), "cut")
	// Its name is free again: an install of it is not refused as taken.
	if out, code := e.run("install", "cut", "--media", "x"); code != 0 {
		t.Fatalf("install of the removed install's name: exit %d\n%s", code, out)
	}
	e.ok("rm", "cut")
}

// TestNoCommit runs a driver that does not report Capabilities.Commit (ADR
// 26-11-03-868): the fake driver with $DISCO_VM_FAKE_NO_COMMIT, or the
// target where it does not commit. Its info says so; commit refuses a
// running VM and a stopped one, and leaves it to start again; create and run
// refuse --from, and make nothing.
func TestNoCommit(t *testing.T) {
	// Asked before newEnv, which on a driver that commits makes e2e-base.
	if tg.driver != "fake" && (env{t: t, root: t.TempDir()}).capabilities().Commit {
		t.Skipf("%s commits", tg.driver)
	}
	e := newEnv(t)
	if e.caps.Commit {
		e = newEnv(t, "DISCO_VM_FAKE_NO_COMMIT=1")
	}
	if e.caps.Commit {
		t.Fatal("the fake driver with $DISCO_VM_FAKE_NO_COMMIT reports commit")
	}
	mustContain(t, e.ok("info"), `"commit": false`)
	t.Cleanup(func() { e.run("rm", "-f", "vm", "copy") })
	e.ok("run", "vm")
	refused := func(what string, args ...string) {
		t.Helper()
		if out, code := e.run(args...); code == 0 || !strings.Contains(out, "not supported by this driver") {
			t.Fatalf("%s on a driver that does not commit (exit %d):\n%s", what, code, out)
		}
	}
	refused("commit of a running VM", "commit", "vm")
	e.ok("stop", "vm")
	refused("commit of a stopped VM", "commit", "vm")
	refused("create --from", "create", "copy", "--from", "vm")
	refused("run --from", "run", "copy", "--from", "vm")
	mustNotList(t, e.ok("ls", "-a"), "copy")
	e.ok("start", "vm")
	e.ok("rm", "-f", "vm")
}

// TestPause pauses a running VM whole (Capabilities.Pause): ls and inspect
// read it paused, its guest is refused naming start, a second pause does
// nothing, start resumes it, and stop shuts a paused one down. A driver
// that does not report it refuses pause: the fake driver with
// $DISCO_VM_FAKE_NO_PAUSE, or the target where it does not pause.
func TestPause(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { e.run("rm", "-f", "frozen") })
	if !e.caps.Pause {
		if tg.driver == "fake" {
			t.Fatal("the fake driver does not report pause")
		}
		e.ok(append([]string{"run", "frozen"}, e.base()...)...)
		if out, code := e.run("pause", "frozen"); code == 0 || !strings.Contains(out, "not supported by this driver") {
			t.Fatalf("pause on a driver that does not pause (exit %d):\n%s", code, out)
		}
		return
	}
	mustContain(t, e.ok("info"), `"pause": true`)
	if out, code := e.run("pause", "nothing"); code == 0 {
		t.Fatalf("pause of no VM (exit %d):\n%s", code, out)
	}
	e.ok(append([]string{"create", "frozen"}, e.base()...)...)
	if out, code := e.run("pause", "frozen"); code == 0 || !strings.Contains(out, "not running") {
		t.Fatalf("pause of a stopped VM (exit %d):\n%s", code, out)
	}
	e.ok("start", "frozen")
	e.ok("pause", "frozen")
	mustList(t, e.ok("ls"), "frozen", "paused")
	mustContain(t, e.ok("inspect", "frozen"), `"state": "paused"`)
	if out, code := e.run(append([]string{"exec", "frozen"}, catArgv("missing.txt")...)...); code == 0 || !strings.Contains(out, "start it") {
		t.Fatalf("exec in a paused VM (exit %d):\n%s", code, out)
	}
	e.ok("pause", "frozen")
	e.ok("start", "frozen")
	mustList(t, e.ok("ls"), "frozen", "running")
	e.ok("cp", writeNote(t), "frozen:"+tg.file("drop"))
	mustContain(t, e.ok(append([]string{"exec", "frozen"}, catArgv("drop/note.txt")...)...), "from host")
	e.ok("pause", "frozen")
	e.ok("stop", "frozen")
	mustList(t, e.ok("ls", "-a"), "frozen", "stopped")
	e.ok("start", "frozen")
	mustContain(t, e.ok(append([]string{"exec", "frozen"}, catArgv("drop/note.txt")...)...), "from host")
	e.ok("rm", "-f", "frozen")
}

// TestNoPause runs the fake driver with $DISCO_VM_FAKE_NO_PAUSE: info says
// it does not pause, pause is refused, and the VM runs on.
func TestNoPause(t *testing.T) {
	if tg.driver != "fake" {
		t.Skip("the fake driver's option")
	}
	e := newEnv(t, "DISCO_VM_FAKE_NO_PAUSE=1")
	mustContain(t, e.ok("info"), `"pause": false`)
	t.Cleanup(func() { e.run("rm", "-f", "plain") })
	e.ok(append([]string{"run", "plain"}, e.base()...)...)
	if out, code := e.run("pause", "plain"); code == 0 || !strings.Contains(out, "not supported by this driver") {
		t.Fatalf("pause on a driver that does not pause (exit %d):\n%s", code, out)
	}
	mustList(t, e.ok("ls"), "plain", "running")
	e.ok("rm", "-f", "plain")
}

// writeNote writes a note for the guest, and returns its path.
func writeNote(t *testing.T) string {
	t.Helper()
	note := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(note, []byte("from host"), 0o644); err != nil {
		t.Fatal(err)
	}
	return note
}

// TestPoolScope exercises the breaking CLI scope rename, including flag
// precedence over the environment and the removal of the old flag.
func TestPoolScope(t *testing.T) {
	if tg.driver != "fake" {
		t.Skip("uses a scratch local store with the fake driver")
	}
	e := env{t: t, root: t.TempDir(), extra: []string{"DISCO_VM_POOL=env-pool"}}
	e.ok("create", "env-vm")
	e.ok("--pool", "flag-pool", "create", "flag-vm")
	mustList(t, e.ok("ls", "-a"), "env-vm")
	mustNotList(t, e.ok("ls", "-a"), "flag-vm")
	mustList(t, e.ok("--pool", "flag-pool", "ls", "-a"), "flag-vm")
	if out, code := e.run("--project", "old", "ls"); code == 0 || !strings.Contains(out, "unknown flag: --project") {
		t.Fatalf("old flag: exit %d, %s", code, out)
	}
	if out, code := e.run("--pool", "bad--pool", "ls"); code == 0 || !strings.Contains(out, "pool") {
		t.Fatalf("invalid pool: exit %d, %s", code, out)
	}
	e.ok("rm", "env-vm")
	e.ok("--pool", "flag-pool", "rm", "flag-vm")
}

// TestPoolHost: a driver that holds no pool's boundary refuses a pool with a
// host, from the flag and the environment, and a host that is no POOL/NAME
// is refused before any driver is made; with no host, reach is refused
// (ADR 26-12-01-532).
func TestPoolHost(t *testing.T) {
	if tg.driver != "fake" {
		t.Skip("uses a scratch local store with the fake driver")
	}
	e := env{t: t, root: t.TempDir()}
	if out, code := e.run("--pool", "pool1", "--pool-host", "provider/pool1", "ls"); code == 0 || !strings.Contains(out, "holds no pool's boundary") {
		t.Fatalf("a pool with a host on fake: exit %d, %s", code, out)
	}
	fromEnv := env{t: t, root: e.root, extra: []string{"DISCO_VM_POOL_HOST=provider/pool1"}}
	if out, code := fromEnv.run("--pool", "pool1", "ls"); code == 0 || !strings.Contains(out, "holds no pool's boundary") {
		t.Fatalf("a pool with a host from the environment on fake: exit %d, %s", code, out)
	}
	if out, code := e.run("--pool-host", "pool1", "ls"); code == 0 || !strings.Contains(out, "--pool-host") {
		t.Fatalf("a host that is no POOL/NAME: exit %d, %s", code, out)
	}
	e.ok("create", "vm")
	t.Cleanup(func() { e.run("rm", "-f", "vm") })
	if out, code := e.run("reach", "vm"); code == 0 || !strings.Contains(out, "a pool with a host") {
		t.Fatalf("the reach of a VM of a pool with no host: exit %d, %s", code, out)
	}
}

// TestCapacityAcrossPools caps the fake driver at one running guest
// ($DISCO_VM_FAKE_MAX_RUNNING): a VM running in one pool keeps another pool's
// from starting, until it stops.
func TestCapacityAcrossPools(t *testing.T) {
	if tg.driver != "fake" {
		t.Skip("uses a scratch local store with the fake driver")
	}
	e := env{t: t, root: t.TempDir(), extra: []string{"DISCO_VM_FAKE_MAX_RUNNING=1"}}
	t.Cleanup(func() {
		e.run("--pool", "a", "rm", "-f", "vm")
		e.run("--pool", "b", "rm", "-f", "vm")
	})
	e.ok("--pool", "a", "run", "vm")
	e.ok("--pool", "b", "create", "vm")
	if out, code := e.run("--pool", "b", "start", "vm"); code == 0 || !strings.Contains(out, "runs at most 1") {
		t.Fatalf("a start in another pool past the cap (exit %d):\n%s", code, out)
	}
	e.ok("--pool", "a", "stop", "vm")
	e.ok("--pool", "b", "start", "vm")
}

// TestExecDoubleDash checks that `exec VM -- COMMAND...` ends exec's flags at
// "--" and runs COMMAND, rather than handing "--" to the guest as argv[0].
func TestExecDoubleDash(t *testing.T) {
	e := newEnv(t)
	e.ok(append([]string{"run", "dd"}, e.base()...)...)
	t.Cleanup(func() { e.run("rm", "-f", "dd") })
	note := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(note, []byte("after the dash"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.ok("cp", note, "dd:"+tg.file("drop"))
	argv := catArgv("drop/note.txt")
	mustContain(t, e.ok(append([]string{"exec", "dd", "--"}, argv...)...), "after the dash")
	// Flags before the instance still apply, and "--" still ends them.
	mustContain(t, e.ok(append([]string{"exec", "-i", "dd", "--"}, argv...)...), "after the dash")
	// A flag before the instance takes effect with "--" after it.
	echo, mark := []string{"echo"}, []string{"sh", "-c", `echo "mark=$MARK"`}
	if runtime.GOOS == "windows" {
		echo, mark = []string{"cmd", "/c", "echo"}, []string{"cmd", "/c", "echo mark=%MARK%"}
	}
	mustContain(t, e.ok(append([]string{"exec", "-e", "MARK=set", "dd", "--"}, mark...)...), "mark=set")
	// A "--" before the instance ends exec's flags as well, alone or with
	// another after the instance.
	mustContain(t, e.ok(append([]string{"exec", "--", "dd"}, argv...)...), "after the dash")
	mustContain(t, e.ok(append([]string{"exec", "--", "dd", "--"}, argv...)...), "after the dash")
	// Only the "--" right after the instance is exec's; a later one is the
	// guest command's.
	mustContain(t, e.ok(append(append([]string{"exec", "dd", "--"}, echo...), "--", "kept")...), "-- kept")
	// A "--" with nothing after it leaves no command to run.
	if out, code := e.run("exec", "dd", "--"); code == 0 || !strings.Contains(out, `a command after "--"`) {
		t.Fatalf("exec with no command after -- (exit %d):\n%s", code, out)
	}
}
