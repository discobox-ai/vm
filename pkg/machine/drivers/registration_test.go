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
	secrets := funcBody(t, read(t, "pkg/machine/secret_test.go"), "TestSecretSends")
	for _, name := range machine.Names() {
		t.Run(name, func(t *testing.T) {
			env, ok := remote(t, name)
			if !ok {
				t.Skip("not a remote driver: its secret declares no Sends")
			}
			// scripts/test-driver.sh reads this line, to look for them in its logs.
			t.Logf("its secret is read from: %s", strings.Join(env, " "))
			if _, err := os.Stat(filepath.Join(repoRoot, "docs/drivers", name+".md")); err != nil {
				t.Errorf("no brief: docs/drivers/%s.md", name)
			}
			if !strings.Contains(design, "](docs/drivers/"+name+".md)") {
				t.Errorf("DESIGN.md doesn't link docs/drivers/%s.md", name)
			}
			// The task runs to the next task, or to the end of the file.
			task := regexp.MustCompile(`(?ms)^  test:` + regexp.QuoteMeta(name) + `:\s*$(.*?)(?:^  \S|\z)`).FindStringSubmatch(taskfile)
			if task == nil {
				t.Errorf("Taskfile.yml has no test:%s task", name)
			} else if pre := preconditions(task[1]); !slices.ContainsFunc(env, func(e string) bool {
				return strings.Contains(pre, "${"+e+"}") || regexp.MustCompile(`\$`+regexp.QuoteMeta(e)+`\b`).MatchString(pre)
			}) {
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

// preconditions is a task's preconditions block: its lines below
// "preconditions:" more indented than it.
func preconditions(task string) string {
	lines := strings.Split(task, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) != "preconditions:" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		var b strings.Builder
		for _, m := range lines[i+1:] {
			// YAML may write the list at the key's own indent.
			mi := len(m) - len(strings.TrimLeft(m, " "))
			if strings.TrimSpace(m) != "" && (mi < indent || mi == indent && !strings.HasPrefix(strings.TrimSpace(m), "- ")) {
				break
			}
			b.WriteString(m + "\n")
		}
		return b.String()
	}
	return ""
}

// funcBody is the source of the top-level function name in src, from its
// "func" to the next top-level one, or to the end.
func funcBody(t *testing.T, src, name string) string {
	t.Helper()
	start := strings.Index(src, "\nfunc "+name+"(")
	if start < 0 {
		t.Fatalf("no func %s", name)
	}
	body := src[start+1:]
	if end := strings.Index(body, "\nfunc "); end >= 0 {
		body = body[:end]
	}
	return body
}

// TestFuncBodyIsOneFunction pins that a case in another test of the same
// file doesn't count as one of TestSecretSends.
func TestFuncBodyIsOneFunction(t *testing.T) {
	src := "package x\n\nfunc TestSecretSends(t *testing.T) {\n\t{\"daytona\", `a`},\n}\n\nfunc TestASecretIsNeverConfiguration(t *testing.T) {\n\t{\"boxd\", `b`},\n}\n"
	body := funcBody(t, src, "TestSecretSends")
	if !strings.Contains(body, "{\"daytona\", `") {
		t.Errorf("TestSecretSends's own case is missing from %q", body)
	}
	if strings.Contains(body, "{\"boxd\", `") {
		t.Errorf("a case of another test is counted: %q", body)
	}
	if got := funcBody(t, src, "TestASecretIsNeverConfiguration"); !strings.Contains(got, "boxd") {
		t.Errorf("the last function runs to the end of the file: %q", got)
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
