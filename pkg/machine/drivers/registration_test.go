package drivers_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// repoRoot is the module's root, from this package's directory.
const repoRoot = "../../.."

// remote says the driver sends its key somewhere: its hypervisor is a
// provider's service, reached with an account's key. It returns the env
// variables the key is read from.
func remote(t *testing.T, name string) ([]string, bool) {
	t.Helper()
	def, err := machine.DefinitionOf(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range def.Secrets {
		if len(s.Sends) > 0 {
			return s.Env, true
		}
	}
	return nil, false
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestEveryRemoteDriverIsRegisteredEverywhere checks, for each registered
// driver whose key goes to a provider, what .agents/skills/new-driver
// (registration.md) asks of one outside its own code. Its subtest of a
// driver that sends its key nowhere skips, saying so: the harness
// (scripts/test-driver.sh) fails a driver whose subtest is missing (not
// registered: no blank import in drivers.go) or skipped (its secret
// declares no Sends). The checks are listed in registration.md.
func TestEveryRemoteDriverIsRegisteredEverywhere(t *testing.T) {
	taskfile := read(t, "Taskfile.yml")
	remoteDoc := read(t, "docs/drivers/remote.md")
	design := read(t, "DESIGN.md")
	machineDesign := read(t, "pkg/machine/DESIGN.md")
	readme := read(t, "README.md")
	agents := read(t, "AGENTS.md")
	secrets := read(t, "pkg/machine/secret_test.go")
	for _, name := range machine.Names() {
		t.Run(name, func(t *testing.T) {
			env, ok := remote(t, name)
			if !ok {
				t.Skip("not a remote driver: its secret declares no Sends")
			}
			if _, err := os.Stat(filepath.Join(repoRoot, "docs/drivers", name+".md")); err != nil {
				t.Errorf("no brief: docs/drivers/%s.md", name)
			}
			if !strings.Contains(design, "docs/drivers/"+name+".md") {
				t.Errorf("DESIGN.md doesn't link docs/drivers/%s.md", name)
			}
			task := regexp.MustCompile(`(?ms)^  test:` + regexp.QuoteMeta(name) + `:\s*$(.*?)^  \S`).FindStringSubmatch(taskfile)
			if task == nil {
				t.Errorf("Taskfile.yml has no test:%s task", name)
			} else if !strings.Contains(task[1], "preconditions:") || !slices.ContainsFunc(env, func(e string) bool { return strings.Contains(task[1], "${"+e+"}") }) {
				t.Errorf("Taskfile.yml's test:%s has no precondition on its key (%v)", name, env)
			}
			if !regexp.MustCompile(`(?m)^\| \| fake .*\| ` + regexp.QuoteMeta(name) + ` \|`).MatchString(design) {
				t.Errorf("DESIGN.md's proof table has no %s column", name)
			}
			if !regexp.MustCompile(`(?m)^\| capability \|.*\| ` + regexp.QuoteMeta(name) + ` \|`).MatchString(machineDesign) {
				t.Errorf("pkg/machine/DESIGN.md's capability table has no %s column", name)
			}
			if !strings.Contains(readme, "](docs/drivers/"+name+".md)") {
				t.Errorf("README.md doesn't link docs/drivers/%s.md", name)
			}
			if !strings.Contains(agents, "test:"+name+" ") {
				t.Errorf("AGENTS.md's commands don't list test:%s", name)
			}
			if !strings.Contains(secrets, "{\""+name+"\", `") {
				t.Errorf("pkg/machine/secret_test.go's TestSecretSends has no case for %s", name)
			}
			if _, err := os.Stat(filepath.Join(repoRoot, "pkg/machine", name, "secret_test.go")); err != nil {
				t.Errorf("pkg/machine/%s has no secret_test.go", name)
			}
			if !strings.Contains(remoteDoc, "test:"+name+"`") {
				t.Errorf("docs/drivers/remote.md's run table has no row for test:%s", name)
			}
			tests := testFuncs(t, filepath.Join(repoRoot, "pkg/machine", name))
			for _, want := range []string{"TestConformance", "TestConformanceFakeAPI"} {
				if !tests[want] {
					t.Errorf("pkg/machine/%s has no %s", name, want)
				}
			}
		})
	}
}

// testFuncs is the top-level test functions declared in a package's
// _test.go files.
func testFuncs(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	decl := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	found := map[string]bool{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllStringSubmatch(string(data), -1) {
			found[m[1]] = true
		}
	}
	return found
}
