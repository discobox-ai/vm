package ubuntuapt_test

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ubuntuStage is one stage on the pin as check:ubuntu wants it: built on
// UBUNTU_IMAGE, running the shared setup from the ubuntu-apt context.
const ubuntuStage = `ARG UBUNTU_IMAGE
FROM ${UBUNTU_IMAGE} AS ubuntu
RUN --mount=type=bind,from=ubuntu-apt,target=/tmp/ubuntu-apt \
    sh /tmp/ubuntu-apt/setup
`

// setupFiles reads scripts/ubuntu-apt, as the check reads it.
func setupFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, name := range []string{"setup", "apt-get-retry"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ubuntu-apt", name))
		if err != nil {
			t.Fatal(err)
		}
		files["scripts/ubuntu-apt/"+name] = string(raw)
	}
	return files
}

// runCheck runs scripts/ubuntu-pin.sh check in a repository of its own
// holding the Taskfile's pin, the given setup files, and one Dockerfile.
func runCheck(t *testing.T, dockerfile string, setup map[string]string) (string, error) {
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
	files := map[string]string{
		"Taskfile.yml":          "vars:\n" + pin + "\n",
		"Dockerfile":            dockerfile,
		"scripts/ubuntu-pin.sh": string(script),
	}
	maps.Copy(files, setup)
	for name, body := range files {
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

// A stage that runs the setup and whose apt steps go through apt-get-retry
// passes.
func TestCheckAcceptsAptThroughAptGetRetry(t *testing.T) {
	out, err := runCheck(t, ubuntuStage+`RUN apt-get-retry update \
    && apt-get-retry full-upgrade -y \
    && apt-get-retry install -y --no-install-recommends \
        ca-certificates \
    && apt-get clean; rm -rf /var/lib/apt/lists/*
`, setupFiles(t))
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
			out, err := runCheck(t, ubuntuStage+step, setupFiles(t))
			if err == nil {
				t.Fatalf("check passed %q:\n%s", step, out)
			}
			if !strings.Contains(out, "update, install or full-upgrade") {
				t.Fatalf("check refused %q but not for its apt:\n%s", step, out)
			}
		})
	}
}

// A stage runs the setup by the two lines every stage does, before its first
// apt step, and writes nothing the setup writes itself.
func TestCheckRefusesAStageThatDoesNotRunTheSetupAsEveryStageDoes(t *testing.T) {
	for name, c := range map[string]struct{ dockerfile, says string }{
		"no setup": {
			"ARG UBUNTU_IMAGE\nFROM ${UBUNTU_IMAGE}\nRUN apt-get-retry update\n",
			"apt-get before the stage writes the mirror list",
		},
		"the setup from another mount": {
			"ARG UBUNTU_IMAGE\nFROM ${UBUNTU_IMAGE}\nRUN --mount=type=bind,source=scripts/ubuntu-apt,target=/tmp/ubuntu-apt \\\n    sh /tmp/ubuntu-apt/setup\n",
			"run the Ubuntu apt setup as every stage does",
		},
		"the mirror list written by hand": {
			ubuntuStage + "RUN echo http://example.com/ubuntu > /etc/apt/mirrors/ubuntu.list\n",
			"written outside scripts/ubuntu-apt/setup",
		},
		"apt-get-retry copied in": {
			ubuntuStage + "COPY apt-get-retry /usr/local/sbin/apt-get-retry\n",
			"written outside scripts/ubuntu-apt/setup",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runCheck(t, c.dockerfile, setupFiles(t))
			if err == nil || !strings.Contains(out, c.says) {
				t.Fatalf("check = %v, want a refusal saying %q:\n%s", err, c.says, out)
			}
		})
	}
}

// The setup is held to the pin's rules: it installs apt-get-retry, ages the
// moving pockets out, and names only http mirrors; and the check refuses,
// rather than passes, when apt-get-retry is missing.
func TestCheckHoldsTheSetupToThePin(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(map[string]string)
		says string
	}{
		"no apt-get-retry installed": {
			func(f map[string]string) {
				f["scripts/ubuntu-apt/setup"] = strings.Replace(f["scripts/ubuntu-apt/setup"], `install -m 0755 "$here/apt-get-retry"`, `cp "$here/apt-get-retry"`, 1)
			},
			"does not install apt-get-retry",
		},
		"no Valid-Until-Max": {
			func(f map[string]string) {
				f["scripts/ubuntu-apt/setup"] = strings.Replace(f["scripts/ubuntu-apt/setup"], " 'Valid-Until-Max: 604800'", "", 1)
			},
			"no Valid-Until-Max",
		},
		"an https mirror": {
			func(f map[string]string) {
				f["scripts/ubuntu-apt/setup"] = strings.Replace(f["scripts/ubuntu-apt/setup"], "http://ftp.osuosl.org", "https://ftp.osuosl.org", 1)
			},
			"an https mirror",
		},
		"a trusted source": {
			func(f map[string]string) {
				f["scripts/ubuntu-apt/apt-get-retry"] += "echo 'Trusted: yes' >/dev/null\n"
			},
			"trusted without its signature",
		},
		"apt-get-retry missing": {
			func(f map[string]string) { delete(f, "scripts/ubuntu-apt/apt-get-retry") },
			"apt-get-retry: missing",
		},
	} {
		t.Run(name, func(t *testing.T) {
			files := setupFiles(t)
			c.edit(files)
			out, err := runCheck(t, ubuntuStage, files)
			if err == nil || !strings.Contains(out, c.says) {
				t.Fatalf("check = %v, want a refusal saying %q:\n%s", err, c.says, out)
			}
		})
	}
}
