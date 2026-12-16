// Package ubuntuapt_test checks apt-get-retry, the retrying apt-get the Ubuntu
// mirror list setup writes into every stage on the Ubuntu pin, run as the
// setup block writes it, with apt-get and apt-helper stubbed. See "Ubuntu" in
// the root DESIGN.md.
package ubuntuapt_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const aptMirrorList = "http://first/ubuntu\tpriority:1\nhttp://down/ubuntu\tpriority:2\nhttp://third/ubuntu\tpriority:3\n"

// retryTarget is where the setup block writes apt-get-retry.
const retryTarget = "/usr/local/sbin/apt-get-retry"

// writeRetryScript runs the setup block's command that writes apt-get-retry,
// from the guest image's Dockerfile (check:ubuntu holds every copy of the
// block to the same text), with its target moved to path.
func writeRetryScript(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "pkg", "guest", "linux", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	// The block's commands each start a line with "&& "; a command's other
	// lines continue it, each ending in a backslash.
	var commands []string
	block := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `case "$(dpkg --print-architecture)" in`) {
			block = true
		}
		if !block {
			continue
		}
		trimmed := strings.TrimSpace(line)
		cont := strings.HasSuffix(trimmed, `\`)
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, `\`))
		if rest, ok := strings.CutPrefix(trimmed, "&& "); ok {
			commands = append(commands, rest)
		} else if len(commands) > 0 {
			commands[len(commands)-1] += " " + trimmed
		}
		if !cont {
			break
		}
	}
	var write string
	for _, c := range commands {
		if strings.HasSuffix(c, "> "+retryTarget) {
			write = c
		}
	}
	if write == "" {
		t.Fatalf("the Dockerfile's mirror list setup has no command ending in > %s", retryTarget)
	}
	write = strings.TrimSuffix(write, retryTarget) + `"$1"`
	if out, err := exec.CommandContext(t.Context(), "sh", "-c", write, "sh", path).CombinedOutput(); err != nil {
		t.Fatalf("writing apt-get-retry: %v\n%s", err, out)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// aptRetryRun runs apt-get-retry with apt-get and apt-helper stubbed.
// apt-get's attempts exit with statuses in turn (the last one repeating),
// "sleep" standing for an attempt that stalls; apt-helper serves every mirror
// but http://down, or none with APT_STUB_ALL_DOWN set in the test's
// environment. It returns apt-get's calls, each its arguments and the mirror
// list it saw, and the script's stderr.
func aptRetryRun(t *testing.T, statuses []string, args ...string) (calls []string, stderr string, err error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("apt-get-retry runs in the Linux image build, with coreutils' timeout")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(dir, "ubuntu.list")
	if err := os.WriteFile(list, []byte(aptMirrorList), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "statuses"), []byte(strings.Join(statuses, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aptGet := `#!/bin/sh
dir=` + dir + `
{ echo "$*"; tr '\t' ' ' <` + list + ` | cut -d' ' -f1 | paste -sd' '; } >>"$dir/calls"
n=$(($(cat "$dir/n" 2>/dev/null || echo 0) + 1)); echo "$n" >"$dir/n"
status=$(sed -n "${n}p" "$dir/statuses"); [ -n "$status" ] || status=$(tail -n1 "$dir/statuses")
if [ "$status" = sleep ]; then exec sleep 30; fi
exit "$status"
`
	helper := `#!/bin/sh
[ -z "${APT_STUB_ALL_DOWN-}" ] || exit 100
for a; do case "$a" in http://down/*) exit 100 ;; esac; done
`
	for name, body := range map[string]string{"apt-get": aptGet, "apt-helper": helper} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "apt-get-retry")
	writeRetryScript(t, script)
	cmd := exec.CommandContext(t.Context(), script, args...)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"APT_RETRY_LIST="+list,
		"APT_RETRY_HELPER="+filepath.Join(bin, "apt-helper"),
		"APT_RETRY_WAIT=0",
		"APT_RETRY_LIMIT=2",
	)
	var out strings.Builder
	cmd.Stderr = &out
	err = cmd.Run()
	if got, readErr := os.ReadFile(list); readErr != nil || string(got) != aptMirrorList {
		t.Fatalf("mirror list after the run = %q, %v; want it as it was", got, readErr)
	}
	raw, readErr := os.ReadFile(filepath.Join(dir, "calls"))
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for i := 0; i+1 < len(lines); i += 2 {
		calls = append(calls, lines[i]+" | "+lines[i+1])
	}
	return calls, out.String(), err
}

func wantCalls(t *testing.T, calls, want []string) {
	t.Helper()
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("apt-get calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

// A mirror mid-sync fails an update (#364: every mirror's index newer than
// the InRelease apt read); the next attempt starts on another mirror, reading
// InRelease again, and succeeds. A mirror that does not answer is left out,
// for the attempt only.
func TestAptGetRetryRepeatsAFailedUpdateLeavingADownMirrorOut(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100", "0"}, "update")
	if err != nil {
		t.Fatalf("apt-get-retry update: %v\n%s", err, stderr)
	}
	wantCalls(t, calls, []string{
		"update --error-on=any | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
	})
	for _, line := range []string{
		"http://down/ubuntu did not serve",
		"attempt 1 leaves it out",
		"apt-get update failed with status 100, attempt 1 of 3",
	} {
		if !strings.Contains(stderr, line) {
			t.Errorf("stderr lacks %q:\n%s", line, stderr)
		}
	}
}

// An update that keeps failing fails the step after the last attempt, with
// apt-get's status.
func TestAptGetRetryGivesUpAfterItsAttempts(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100"}, "update")
	var exit *exec.ExitError
	if err == nil || !errors.As(err, &exit) || exit.ExitCode() != 100 {
		t.Fatalf("apt-get-retry update = %v, want exit status 100\n%s", err, stderr)
	}
	if len(calls) != 3 {
		t.Fatalf("apt-get ran %d times, want 3:\n%s", len(calls), strings.Join(calls, "\n"))
	}
}

// An install retries only its download, a stalled attempt cut off at the
// limit and retried against the indexes it had (a slow mirror is no reason to
// read another's), and then installs once from what was downloaded, with the
// mirror list as the image keeps it.
func TestAptGetRetryRetriesAnInstallsDownloadAndInstallsOnce(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"sleep", "0", "0"}, "install", "-y", "jq")
	if err != nil {
		t.Fatalf("apt-get-retry install: %v\n%s", err, stderr)
	}
	wantCalls(t, calls, []string{
		"install --download-only -y jq | http://first/ubuntu http://third/ubuntu",
		"install --download-only -y jq | http://third/ubuntu http://first/ubuntu",
		"install -y jq | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	})
	if !strings.Contains(stderr, "apt-get install took over 2s, attempt 1 of 3") {
		t.Errorf("stderr does not name the stalled attempt:\n%s", stderr)
	}
}

// A full-upgrade is retried as an install is: its download, then the upgrade
// once, from the cache.
func TestAptGetRetryRetriesAFullUpgradesDownloadAndUpgradesOnce(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"sleep", "0", "0"}, "full-upgrade", "-y")
	if err != nil {
		t.Fatalf("apt-get-retry full-upgrade: %v\n%s", err, stderr)
	}
	wantCalls(t, calls, []string{
		"full-upgrade --download-only -y | http://first/ubuntu http://third/ubuntu",
		"full-upgrade --download-only -y | http://third/ubuntu http://first/ubuntu",
		"full-upgrade -y | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	})
	if !strings.Contains(stderr, "apt-get full-upgrade took over 2s, attempt 1 of 3") {
		t.Errorf("stderr does not name the stalled attempt:\n%s", stderr)
	}
}

// A mirror staler than the one an earlier step read serves indexes the
// install cannot resolve, so an install's retry reads the indexes again, from
// the mirrors its attempt reads, before it downloads; an update that fails
// there fails the attempt, and says so.
func TestAptGetRetryReadsTheIndexesAgainBeforeRetryingAnInstall(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100", "100", "0", "0", "0"}, "install", "-y", "dbus-x11")
	if err != nil {
		t.Fatalf("apt-get-retry install: %v\n%s", err, stderr)
	}
	wantCalls(t, calls, []string{
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
		"update --error-on=any | http://first/ubuntu http://third/ubuntu",
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"install -y dbus-x11 | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	})
	for _, line := range []string{
		"apt-get install failed with status 100, attempt 1 of 3",
		"apt-get update failed with status 100, attempt 2 of 3",
	} {
		if !strings.Contains(stderr, line) {
			t.Errorf("stderr lacks %q:\n%s", line, stderr)
		}
	}
}

// Once an install has read the indexes again, a download that then times out
// keeps them: the next attempt retries the download alone.
func TestAptGetRetryKeepsReadIndexesWhenADownloadTimesOut(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"100", "0", "sleep", "0", "0"}, "install", "-y", "dbus-x11")
	if err != nil {
		t.Fatalf("apt-get-retry install: %v\n%s", err, stderr)
	}
	wantCalls(t, calls, []string{
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"update --error-on=any | http://third/ubuntu http://first/ubuntu",
		"install --download-only -y dbus-x11 | http://third/ubuntu http://first/ubuntu",
		"install --download-only -y dbus-x11 | http://first/ubuntu http://third/ubuntu",
		"install -y dbus-x11 | http://first/ubuntu http://down/ubuntu http://third/ubuntu",
	})
	if !strings.Contains(stderr, "apt-get install took over 2s, attempt 2 of 3") {
		t.Errorf("stderr does not name the stalled attempt:\n%s", stderr)
	}
}

// With no mirror answering, an attempt reads them all, rather than none, and
// says so.
func TestAptGetRetryReadsEveryMirrorWhenNoneAnswers(t *testing.T) {
	t.Setenv("APT_STUB_ALL_DOWN", "1")
	calls, stderr, err := aptRetryRun(t, []string{"0"}, "update")
	if err != nil {
		t.Fatalf("apt-get-retry update: %v\n%s", err, stderr)
	}
	wantCalls(t, calls, []string{"update --error-on=any | http://first/ubuntu http://down/ubuntu http://third/ubuntu"})
	if !strings.Contains(stderr, "no mirror served") || !strings.Contains(stderr, "attempt 1 reads them all") || strings.Contains(stderr, "leaves it out") {
		t.Errorf("stderr does not say the attempt reads every mirror:\n%s", stderr)
	}
}

// Anything but update, install or full-upgrade is refused before apt-get runs.
func TestAptGetRetryRefusesOtherCommands(t *testing.T) {
	calls, stderr, err := aptRetryRun(t, []string{"0"}, "upgrade", "-y")
	var exit *exec.ExitError
	if err == nil || !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("apt-get-retry upgrade = %v, want exit status 2\n%s", err, stderr)
	}
	if len(calls) != 0 || !strings.Contains(stderr, "usage:") {
		t.Fatalf("apt-get calls %q, stderr %q; want none, and the usage", calls, stderr)
	}
}
