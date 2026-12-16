package ubuntuapt_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ubuntuStage returns the guest image's Dockerfile up to the end of its
// mirror list setup: one stage on the pin, as check:ubuntu wants it.
func ubuntuStage(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "pkg", "guest", "linux", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "FROM ${UBUNTU_IMAGE} AS ubuntu\n")
	end := strings.Index(text, `echo "apt reads `)
	if start < 0 || end < start {
		t.Fatal("the guest image's Dockerfile has no ubuntu stage ending in its mirror list setup")
	}
	end += strings.IndexByte(text[end:], '\n') + 1
	return "ARG UBUNTU_IMAGE\n" + text[start:end]
}

// runCheck runs scripts/ubuntu-pin.sh check in a repository of its own
// holding the Taskfile's pin and one Dockerfile.
func runCheck(t *testing.T, dockerfile string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("check:ubuntu is a bash script")
	}
	dir := t.TempDir()
	taskfile, err := os.ReadFile(filepath.Join("..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var pin string
	for line := range strings.SplitSeq(string(taskfile), "\n") {
		if strings.HasPrefix(line, "  UBUNTU_IMAGE: ") {
			pin = line
		}
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ubuntu-pin.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"Taskfile.yml":          "vars:\n" + pin + "\n",
		"Dockerfile":            dockerfile,
		"scripts/ubuntu-pin.sh": string(script),
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, out)
		}
	}
	cmd := exec.CommandContext(t.Context(), "bash", "scripts/ubuntu-pin.sh", "check")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A stage whose apt steps go through apt-get-retry passes.
func TestCheckAcceptsAptThroughAptGetRetry(t *testing.T) {
	out, err := runCheck(t, ubuntuStage(t)+`RUN apt-get-retry update \
    && apt-get-retry full-upgrade -y \
    && apt-get-retry install -y --no-install-recommends \
        ca-certificates \
    && apt-get clean; rm -rf /var/lib/apt/lists/*
`)
	if err != nil {
		t.Fatalf("check refused apt through apt-get-retry: %v\n%s", err, out)
	}
}

// Any other way to run apt reads the mirrors with no retry, and is refused.
func TestCheckRefusesAptOutsideAptGetRetry(t *testing.T) {
	for name, step := range map[string]string{
		"bare update":             "RUN apt-get update\n",
		"bare install":            "RUN DEBIAN_FRONTEND=noninteractive apt-get install -y jq\n",
		"option before command":   "RUN apt-get -o Acquire::Retries=3 install -y jq\n",
		"command on next line":    "RUN apt-get \\\n    install -y jq\n",
		"full path":               "RUN /usr/bin/apt-get update\n",
		"build-dep":               "RUN apt-get build-dep -y jq\n",
		"apt":                     "RUN apt install -y jq\n",
		"apt by its path":         "RUN /usr/bin/apt install -y jq\n",
		"apt-get-retry upgrade":   "RUN apt-get-retry upgrade -y\n",
		"apt-get-retry next line": "RUN apt-get-retry \\\n    update\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runCheck(t, ubuntuStage(t)+step)
			if err == nil {
				t.Fatalf("check passed %q:\n%s", step, out)
			}
			if !strings.Contains(out, "update, install or full-upgrade") {
				t.Fatalf("check refused %q but not for its apt:\n%s", step, out)
			}
		})
	}
}

// The setup block writes apt-get-retry, or the check refuses it.
func TestCheckRefusesASetupWithoutAptGetRetry(t *testing.T) {
	stage := strings.Replace(ubuntuStage(t), "> /usr/local/sbin/apt-get-retry \\", "> /usr/local/sbin/apt-retry \\", 1)
	out, err := runCheck(t, stage)
	if err == nil || !strings.Contains(out, "writes no /usr/local/sbin/apt-get-retry") {
		t.Fatalf("check of a setup with no apt-get-retry = %v:\n%s", err, out)
	}
}
