// Package pullbase_test runs scripts/pull-base.sh with docker stubbed. See
// "Ubuntu" in the root DESIGN.md.
package pullbase_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	digest = "sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db"
	image  = "public.ecr.aws/docker/library/ubuntu:resolute-20261105.1@" + digest
	mirror = "mirror.gcr.io/library/ubuntu@" + digest

	noRule = `{"rules":[]}` + "\n"
	stale  = "an earlier run's\n"
	toRule = `{"rules":[{"action":"CONVERT","selector":{"identifier":"docker-image://` + image +
		`"},"updates":{"identifier":"docker-image://` + mirror + `"}}]}` + "\n"
)

// docker answers as the daemon does while the registries named in $REFUSE are
// over their data limit, and logs each pull's image to $PULLS.
const docker = `#!/bin/sh
case "$1" in
version) exit 0 ;;
image)
	# image inspect: $HELD names the image the store holds.
	for image; do :; done
	[ "$image" != "$HELD" ] || echo linux ;;
pull)
	for image; do :; done
	echo "$4 $image" >>"$PULLS"
	for r in $REFUSE; do
		case $image in
		"$r"/*) echo "Error response from daemon: toomanyrequests: Data limit exceeded" >&2; exit 1 ;;
		esac
	done
	exit 0 ;;
*) exit 1 ;;
esac
`

func TestPullBase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pull-base.sh is a POSIX shell script")
	}
	const amd, arm = "linux/amd64", "linux/arm64"
	for _, tc := range []struct {
		name      string
		platforms string
		refuse    string
		held      string
		// read says whether the build reads the policy the script writes.
		read   bool
		fails  bool
		pulls  []string
		policy string
	}{
		{name: "public ECR answers", read: true, pulls: []string{amd + " " + image}, policy: noRule},
		{name: "public ECR over its limit", refuse: "public.ecr.aws", read: true,
			pulls: []string{amd + " " + image, amd + " " + mirror}, policy: toRule},
		{name: "every platform from one registry", platforms: arm + "," + amd, refuse: "public.ecr.aws", read: true,
			pulls: []string{amd + " " + image, amd + " " + mirror, arm + " " + mirror}, policy: toRule},
		{name: "a platform named twice", platforms: amd + "," + amd, read: true, pulls: []string{amd + " " + image}, policy: noRule},
		{name: "held from public ECR", held: image, read: true, policy: noRule},
		{name: "held from the mirror", held: mirror, refuse: "public.ecr.aws mirror.gcr.io", read: true, policy: toRule},
		{name: "both over their limit", refuse: "public.ecr.aws mirror.gcr.io", read: true, fails: true,
			pulls: []string{amd + " " + image, amd + " " + mirror, amd + " " + image, amd + " " + mirror}, policy: stale},
		{name: "no build reads a policy", refuse: "public.ecr.aws", fails: true,
			pulls: []string{amd + " " + image, amd + " " + image}, policy: stale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0o755); err != nil {
				t.Fatal(err)
			}
			// An earlier run's file, which a pull that succeeds replaces.
			policy := filepath.Join(dir, "policy.json")
			if err := os.WriteFile(policy, []byte(stale), 0o644); err != nil {
				t.Fatal(err)
			}
			pulls := filepath.Join(dir, "pulls")
			read := ""
			if tc.read {
				read = policy
			}
			platforms := tc.platforms
			if platforms == "" {
				platforms = amd
			}
			// Opened here so go test's cache sees a change to the script.
			if _, err := os.ReadFile("../../scripts/pull-base.sh"); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh", "../../scripts/pull-base.sh", image, platforms, "move the pin")
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"PULL_BASE_ATTEMPTS=2", "PULL_BASE_DELAY=0", "REFUSE="+tc.refuse, "HELD="+tc.held, "PULLS="+pulls,
				"PULL_BASE_POLICY="+policy, "EXPERIMENTAL_BUILDKIT_SOURCE_POLICY="+read)
			out, err := cmd.CombinedOutput()
			if failed := err != nil; failed != tc.fails {
				t.Fatalf("pull-base.sh: %v, want failure %v\n%s", err, tc.fails, out)
			}
			want := strings.Join(tc.pulls, "\n")
			if got := strings.TrimSpace(contents(t, pulls)); got != want {
				t.Errorf("pulled %q, want %q\n%s", got, want, out)
			}
			if got := contents(t, policy); got != tc.policy {
				t.Errorf("policy %q, want %q", got, tc.policy)
			}
		})
	}
}

// Every task that builds after pull:ubuntu reads the policy that pull wrote,
// from a file no other such task writes: without it the build asks public ECR
// whatever the pull did.
func TestTaskfileReadsThePolicy(t *testing.T) {
	b, err := os.ReadFile("../../Taskfile.yml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Tasks map[string]struct {
			Env  map[string]any
			Deps []yaml.Node
		}
	}
	if err := yaml.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	owner := map[string]string{}
	for name, task := range file.Tasks {
		for _, node := range task.Deps {
			var dep struct {
				Task string
				Vars struct {
					Policy string `yaml:"POLICY"`
				}
			}
			if node.Kind != yaml.MappingNode {
				continue
			}
			if err := node.Decode(&dep); err != nil {
				t.Fatal(err)
			}
			if dep.Task != "pull:ubuntu" {
				continue
			}
			policy := dep.Vars.Policy
			if other, ok := owner[policy]; policy == "" || ok {
				t.Errorf("%s: POLICY %q, want one of its own (%s has it)", name, policy, other)
			}
			owner[policy] = name
			for _, v := range []string{"PULL_BASE_POLICY", "EXPERIMENTAL_BUILDKIT_SOURCE_POLICY"} {
				if task.Env[v] != policy {
					t.Errorf("%s: %s = %v, want its POLICY %q", name, v, task.Env[v], policy)
				}
			}
		}
	}
	if len(owner) == 0 {
		t.Error("no task depends on pull:ubuntu")
	}
}

// contents is the file's contents, empty when there is no file.
func contents(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}
