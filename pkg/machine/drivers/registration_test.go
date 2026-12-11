package drivers_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// repoRoot is the module's root, from this package's directory.
const repoRoot = "../../.."

// remote says the driver sends its key somewhere: its hypervisor is a
// provider's service, reached with an account's key.
func remote(t *testing.T, name string) bool {
	t.Helper()
	def, err := machine.DefinitionOf(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range def.Secrets {
		if len(s.Sends) > 0 {
			return true
		}
	}
	return false
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestEveryRemoteDriverIsRegisteredEverywhere checks that each registered
// driver whose key goes to a provider has what .agents/skills/new-driver
// (registration.md) asks of one outside its own code: a brief, a fake API
// that CI runs the conformance suite against, a live conformance run that
// skips without the key, a task that runs it and internal/e2e live, a row
// in docs/drivers/remote.md, and a link in the root DESIGN.md. A driver
// added without them fails here, offline, before anyone runs it live.
func TestEveryRemoteDriverIsRegisteredEverywhere(t *testing.T) {
	taskfile := read(t, "Taskfile.yml")
	remoteDoc := read(t, "docs/drivers/remote.md")
	design := read(t, "DESIGN.md")
	for _, name := range machine.Names() {
		if !remote(t, name) {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if _, err := os.Stat(filepath.Join(repoRoot, "docs/drivers", name+".md")); err != nil {
				t.Errorf("no brief: docs/drivers/%s.md", name)
			}
			if !strings.Contains(design, "docs/drivers/"+name+".md") {
				t.Errorf("DESIGN.md doesn't link docs/drivers/%s.md", name)
			}
			if !regexp.MustCompile(`(?m)^  test:` + regexp.QuoteMeta(name) + `:\s*$`).MatchString(taskfile) {
				t.Errorf("Taskfile.yml has no test:%s task", name)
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
