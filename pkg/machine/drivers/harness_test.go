package drivers_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// stubGo is a go command for scripts/test-driver.sh to run: it prints the
// stage's canned output from $STUB_DIR/<stage> and exits with
// $STUB_DIR/<stage>.code, the stage told from its -run pattern or package;
// like the real one, it fails outside the module's root.
const stubGo = `#!/bin/sh
# The real go finds ./pkg/... only from the module's root.
[ -f go.mod ] || { echo "stub go: run outside the module" >&2; exit 1; }
case "$*" in
*TestEveryRemoteDriverIsRegisteredEverywhere*) s=registration ;;
*TestEveryDriverRefusesWhatItDoesNotDeclare*) s=refusals ;;
*TestSecrets*) s=definition ;;
*TestConformanceFakeAPI*) s=fake-api ;;
*) s=other ;;
esac
cat "$STUB_DIR/$s" 2>/dev/null
# The pool internal/e2e was given, for a test that asks.
case "$*" in *internal/e2e*) [ -z "${STUB_POOLS:-}" ] || echo "${DISCO_VM_E2E_POOL:-}" >>"$STUB_POOLS" ;; esac
# A stage that fails, for a test of what the script goes on to: STUB_FAIL
# names stages, and conformance is the one run of ./pkg/machine/<driver>
# under -run TestConformance.
case "$*" in *internal/e2e*) ;; *"^TestConformance\$"*) case ",${STUB_FAIL:-}," in *,conformance,*) exit 1 ;; esac ;; esac
case ",${STUB_FAIL:-}," in *",$s,"*) exit 1 ;; esac
# An interrupted run: the script, this one's parent, is stopped.
[ "$s" != other ] || [ -z "${STUB_STOPS:-}" ] || kill -TERM "$PPID"
exit "$(cat "$STUB_DIR/$s.code" 2>/dev/null || echo 0)"
`

// TestTestDriverScript runs scripts/test-driver.sh offline against a stub go
// command, and checks each stage's verdict, the reason it prints and its
// exit code: the counting a new driver is held to, without a provider.
func TestTestDriverScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripts/test-driver.sh is a POSIX sh script")
	}
	script, err := filepath.Abs(filepath.Join(repoRoot, "scripts", "test-driver.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Read here so that go test's cache knows the script: sh opening it
	// is invisible to the cache, and a cached pass would outlive an edit.
	if _, err := os.ReadFile(script); err != nil {
		t.Fatal(err)
	}
	pass := func(test string) string {
		return "=== RUN   " + test + "\n--- PASS: " + strings.Split(test, "/")[0] + " (0.00s)\n    --- PASS: " + test + " (0.00s)\nPASS\n"
	}
	definition := ""
	for _, test := range []string{"TestSecrets", "TestSizes", "TestPrivileged", "TestBaseFormat", "TestEveryDriverDecodesItsDefinition"} {
		definition += pass(test + "/x1")
	}
	good := map[string]string{
		"registration": "    registration_test.go:64: its secret is read from: X1_API_KEY X1_LOGIN\n" + pass("TestEveryRemoteDriverIsRegisteredEverywhere/x1"),
		"refusals":     pass("TestEveryDriverRefusesWhatItDoesNotDeclare/x1"),
		"definition":   definition,
		"fake-api":     "--- PASS: TestConformanceFakeAPI (1.00s)\n    --- PASS: TestConformanceFakeAPI/boot (0.10s)\n    --- SKIP: TestConformanceFakeAPI/sizes (0.00s)\nok\n",
	}
	for _, tc := range []struct {
		name   string
		stage  string // the stage whose output replaces the good one
		output string
		code   int
		want   []string // in the script's output
		reject []string // not in it
		exit   int
		// fromRoot runs it as scripts/test-driver.sh from the repository's
		// root, the relative path a CDPATH would capture.
		fromRoot bool
	}{
		{name: "run as scripts/test-driver.sh, with a CDPATH", fromRoot: true, want: []string{"registration  ok "}, exit: 0},
		{name: "every stage passes", want: []string{"registration  ok ", "definition    ok             5 pass", "fake-api      ok             2 pass   1 skip"}, exit: 0},
		{
			name: "not registered", stage: "registration",
			output: "--- PASS: TestEveryRemoteDriverIsRegisteredEverywhere (0.00s)\ntesting: warning: no tests to run\nPASS\n",
			want:   []string{"registration  not found", "x1 is not a registered driver"}, exit: 1,
		},
		{
			name: "not remote", stage: "registration",
			output: "    --- SKIP: TestEveryRemoteDriverIsRegisteredEverywhere/x1 (0.00s)\n        registration_test.go:62: not a remote driver: its secret declares no Sends\nPASS\n",
			want:   []string{"registration  skipped", "registration_test.go:62: not a remote driver"}, exit: 1,
		},
		{
			name: "a definition test missing", stage: "definition",
			output: strings.Replace(definition, pass("TestSizes/x1"), "", 1),
			want:   []string{"definition    ran 4/5"}, exit: 1,
		},
		{
			name: "a build failure", stage: "fake-api", code: 1,
			output: "# github.com/discobox-ai/vm/pkg/machine/x1\npkg/machine/x1/x1.go:3:9: undefined: nope\nFAIL\tgithub.com/discobox-ai/vm/pkg/machine/x1 [build failed]\nFAIL\n",
			want:   []string{"fake-api      FAILED         0 pass", "x1.go:3:9: undefined: nope"}, exit: 1,
		},
		{
			name: "a timeout", stage: "fake-api", code: 1,
			output: "=== RUN   TestConformanceFakeAPI/chatty\n    machinetest.go:10: progress, not the reason\n    --- PASS: TestConformanceFakeAPI/chatty (1.00s)\npanic: test timed out after 3s\n\trunning tests:\n\t\tTestConformanceFakeAPI/slow (3s)\n\ngoroutine 7 [running]:\nmain.slow()\nFAIL\n",
			want:   []string{"fake-api      FAILED ", "panic: test timed out after 3s", "TestConformanceFakeAPI/slow (3s)"},
			reject: []string{"progress, not the reason", "goroutine 7"}, exit: 1,
		},
		{
			name: "every test skipped, from a file whose name has a digit", stage: "fake-api",
			output: "--- SKIP: TestConformanceFakeAPI (0.00s)\n    e2e_test.go:120: set X1_API_KEY to run it\nlast log line one\nlast log line two\nPASS\nok\n",
			want:   []string{"fake-api      ran nothing", "e2e_test.go:120: set X1_API_KEY to run it"}, exit: 1,
		},
		{
			name: "a failing test", stage: "fake-api", code: 1,
			output: "    --- FAIL: TestConformanceFakeAPI/boot (0.10s)\n--- FAIL: TestConformanceFakeAPI (1.00s)\nFAIL\n",
			want:   []string{"fake-api      FAILED ", "--- FAIL: TestConformanceFakeAPI/boot"}, exit: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			stub := filepath.Join(dir, "stub")
			for _, d := range []string{bin, stub} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(stubGo), 0o755); err != nil { //nolint:gosec // G306: the stub must run
				t.Fatal(err)
			}
			for stage, out := range good {
				code := 0
				if stage == tc.stage {
					out, code = tc.output, tc.code
				}
				if err := os.WriteFile(filepath.Join(stub, stage), []byte(out), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(stub, stage+".code"), []byte(strconv.Itoa(code)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// An earlier live run's log, which this offline run must remove.
			logs := filepath.Join(dir, "logs")
			if err := os.Mkdir(logs, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(logs, "e2e.log"), []byte("--- PASS: TestOld (0.00s)\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// A CDPATH with a scripts directory of its own must not move the
			// script's cd.
			decoy := filepath.Join(dir, "decoy")
			if err := os.MkdirAll(filepath.Join(decoy, "scripts"), 0o755); err != nil {
				t.Fatal(err)
			}
			// Run from outside the repository: the script finds its own root,
			// and the relative log directory stays the caller's.
			cmd := exec.CommandContext(t.Context(), "sh", script, "x1") //nolint:gosec // G204: the repository's own script
			cmd.Dir = dir
			logsDir := ""
			if tc.fromRoot {
				cmd = exec.CommandContext(t.Context(), "sh", filepath.Join("scripts", "test-driver.sh"), "x1") //nolint:gosec // G204: the repository's own script
				cmd.Dir = filepath.Dir(filepath.Dir(script))
				// As Task runs it, naming the caller's directory.
				logsDir = dir
			}
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "STUB_DIR="+stub, "TEST_DRIVER_LOGS=logs", "TEST_DRIVER_DIR="+logsDir, "CDPATH="+decoy, "LIVE=")
			out, err := cmd.CombinedOutput()
			exit := 0
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				exit = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if exit != tc.exit {
				t.Errorf("exit %d, want %d\n%s", exit, tc.exit, out)
			}
			for _, w := range tc.want {
				if !strings.Contains(string(out), w) {
					t.Errorf("output lacks %q\n%s", w, out)
				}
			}
			for _, r := range tc.reject {
				if strings.Contains(string(out), r) {
					t.Errorf("output holds %q\n%s", r, out)
				}
			}
			if _, err := os.Stat(filepath.Join(logs, "e2e.log")); !os.IsNotExist(err) {
				t.Errorf("an earlier run's e2e.log is still in the logs: %v", err)
			}
			if _, err := os.Stat(filepath.Join(logs, "registration.log")); err != nil {
				t.Errorf("the relative log directory has no registration.log: %v", err)
			}
		})
	}
	// live runs the script with LIVE=1, each stage passing, and conformance
	// printing what the key file's variable holds.
	live := func(t *testing.T, conformance string, env ...string) (string, int) {
		t.Helper()
		dir := t.TempDir()
		bin, stub := filepath.Join(dir, "bin"), filepath.Join(dir, "stub")
		for _, d := range []string{bin, stub} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(bin, "go"), []byte(stubGo), 0o755); err != nil { //nolint:gosec // G306: the stub must run
			t.Fatal(err)
		}
		for stage, out := range good {
			if err := os.WriteFile(filepath.Join(stub, stage), []byte(out), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(stub, "other"), []byte(conformance), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, vars := range map[string]string{
			"x1.env":   "X1_API_KEY=not-a-real-key-0123\n",
			"crlf.env": "X1_API_KEY=not-a-real-key-0123\r\n",
			// The shell runs what follows the space as a command.
			"space.env": "X1_API_KEY= not-a-real-key-0123\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(vars), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Traced, as the shell that printed a key was.
		cmd := exec.CommandContext(t.Context(), "sh", "-x", script, "x1") //nolint:gosec // G204: the repository's own script
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "STUB_DIR="+stub, "TEST_DRIVER_LOGS=logs", "TEST_DRIVER_DIR=", "LIVE=1")
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			return string(out), ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	t.Run("a live run goes no further than a failed stage", func(t *testing.T) {
		for _, fail := range []string{"registration", "fake-api", "conformance"} {
			pools := filepath.Join(t.TempDir(), "pools")
			out, exit := live(t, pass("TestConformance/boot"), "STUB_FAIL="+fail, "STUB_POOLS="+pools)
			if exit == 0 || strings.Contains(out, "e2e pool") {
				t.Errorf("%s failed: exit %d\n%s\nwant a failure that never reached the e2e stage", fail, exit, out)
			}
			if b, _ := os.ReadFile(pools); len(b) > 0 {
				t.Errorf("%s failed, and internal/e2e ran in pool %q", fail, b)
			}
		}
	})
	t.Run("a key file, and a log that holds the key", func(t *testing.T) {
		out, exit := live(t, pass("TestConformance/boot")+"sent not-a-real-key-0123\n", "TEST_DRIVER_ENV=x1.env")
		if exit != 1 || !strings.Contains(out, "secrets       FAILED") || !strings.Contains(out, "X1_API_KEY is in ") || !strings.Contains(out, "conformance.log") {
			t.Errorf("exit %d\n%s\nwant 1, naming X1_API_KEY and conformance.log", exit, out)
		}
		if strings.Contains(out, "not-a-real-key-0123") {
			t.Errorf("the output holds the key:\n%s", out)
		}
	})
	t.Run("a reason that holds the key", func(t *testing.T) {
		for _, conformance := range []string{
			"panic: Get \"https://x1.test/?k=not-a-real-key-0123\"\n\trunning tests:\n\t\tTestConformance/not-a-real-key-0123 (3s)\n\nFAIL\n",
			"    x1_test.go:3: not-a-real-key-0123 and not-a-real-key-0123\nlast line not-a-real-key-0123\nFAIL\n",
			"    --- FAIL: TestConformance/not-a-real-key-0123 (0.10s)\nFAIL\n",
		} {
			out, exit := live(t, conformance, "TEST_DRIVER_ENV=x1.env")
			if exit != 1 || strings.Contains(out, "not-a-real-key-0123") || !strings.Contains(out, "[X1_API_KEY]") || !strings.Contains(out, "secrets       FAILED") {
				t.Errorf("exit %d\n%s\nwant 1, the key's variable in its place", exit, out)
			}
		}
	})
	t.Run("a slow test whose name holds the key", func(t *testing.T) {
		out, exit := live(t, "    --- PASS: TestConformance/not-a-real-key-0123 (400.00s)\nok\n", "TEST_DRIVER_ENV=x1.env")
		if exit != 1 || strings.Contains(out, "not-a-real-key-0123") || !strings.Contains(out, "slow: TestConformance/[X1_API_KEY] took 400s") {
			t.Errorf("exit %d\n%s\nwant 1, the key's variable in its place", exit, out)
		}
	})
	t.Run("secrets by another name", func(t *testing.T) {
		for _, v := range []struct{ name, value string }{
			// Named as a secret is.
			{"X1_CREDENTIALS", "super-secret-value"}, {"X1_PAT", "super-secret-value"}, {"X1_ACCESS_KEY_ID", "super-secret-value"},
			// Declared by the driver (registration's log), whatever its name
			// and however short.
			{"X1_LOGIN", "short1"},
		} {
			out, exit := live(t, pass("TestConformance/boot")+"sent "+v.value+"\n", v.name+"="+v.value)
			if exit != 1 || !strings.Contains(out, v.name+" is in ") || strings.Contains(out, v.value) {
				t.Errorf("%s: exit %d\n%s\nwant 1, naming the variable", v.name, exit, out)
			}
		}
		// No secret: a setting, where a secret is sent or kept, and a
		// log that names the variable itself.
		for _, v := range []string{"X1_REGION=somewhere-in-the-us", "X1_TOKEN_URL=https://auth.x1.test/token", "X1_KEY_FILE=/somewhere/x1.key", "CREDENTIALS_DIRECTORY=/run/credentials/x1.service", "GOOGLE_APPLICATION_CREDENTIALS=/somewhere/x1.json"} {
			name, value, _ := strings.Cut(v, "=")
			out, exit := live(t, pass("TestConformance/boot")+"sent "+value+", set X1_API_KEY and X1_LOGIN \n", v)
			if exit != 0 || strings.Contains(out, name) || strings.Contains(out, "FAILED") || !strings.Contains(out, "secrets       not checked") {
				t.Errorf("%s: exit %d\n%s\nwant 0, with no secret to check", name, exit, out)
			}
		}
	})
	t.Run("a secret of several lines, or with space around it", func(t *testing.T) {
		for _, v := range []struct{ env, logged string }{
			{"X1_CREDENTIALS=-----BEGIN X-----\nnot-a-real-line-0123\n-----END X-----\n", "not-a-real-line-0123"},
			{"TEST_DRIVER_ENV=crlf.env", "not-a-real-key-0123"},
		} {
			out, exit := live(t, "panic: sent "+v.logged+" to x1\nFAIL\n", v.env)
			if exit != 1 || strings.Contains(out, v.logged) || !strings.Contains(out, " is in ") {
				t.Errorf("%q: exit %d\n%s\nwant 1, naming the variable and not its value", v.env, exit, out)
			}
		}
	})
	t.Run("secrets that overlap, end in a newline, or are in a URL", func(t *testing.T) {
		for _, v := range []struct {
			env         []string
			logged, not string
		}{
			{[]string{"X1_API_KEY=key-0123456789-tail", "X1_OLD_KEY=key-0123456789"}, "key-0123456789-tail", "-tail"},
			{[]string{"X1_API_KEY=abcdef12\n"}, "abcdef12", "abcdef12"},
			{[]string{"X1_API_KEY=abc+def/ghijkl=="}, "https://x1.test/?k=abc%2Bdef%2Fghijkl%3D%3D", "ghijkl"},
			// Encoded in part, as url.PathEscape does, and as url.QueryEscape.
			{[]string{"X1_API_KEY=abc+def/ghijkl=="}, "https://x1.test/v1/abc+def%2Fghijkl==/x", "ghijkl"},
			{[]string{"X1_API_KEY=a b(c)*!d[e]f^g\\h.ijkl"}, "https://x1.test/?k=a+b%28c%29%2A%21d%5be%5Df%5Eg%5Ch.ijkl", "ijkl"},
			{[]string{"X1_API_KEY=a b(c)*!d[e]f^g\\h.ijkl"}, "a b(c)*!d[e]f^g\\h.ijkl", "ijkl"},
		} {
			out, exit := live(t, "panic: sent "+v.logged+"\nFAIL\n", v.env...)
			if exit != 1 || strings.Contains(out, v.not) || !strings.Contains(out, "X1_API_KEY is in ") {
				t.Errorf("%q: exit %d\n%s\nwant 1, naming X1_API_KEY and holding no part of it", v.env, exit, out)
			}
		}
	})
	t.Run("a declared secret in an offline stage", func(t *testing.T) {
		api := good["fake-api"]
		good["fake-api"] = "panic: sent short1\nFAIL\n"
		defer func() { good["fake-api"] = api }()
		if out, exit := live(t, pass("TestConformance/boot"), "X1_LOGIN=short1"); exit != 1 || strings.Contains(out, "short1") || !strings.Contains(out, "X1_LOGIN is in ") {
			t.Errorf("exit %d\n%s\nwant 1, naming the variable and not its value", exit, out)
		}
	})
	t.Run("a key file with a space after the equals sign", func(t *testing.T) {
		out, exit := live(t, pass("TestConformance/boot"), "TEST_DRIVER_ENV=space.env")
		if exit != 2 || !strings.Contains(out, "space.env") || strings.Contains(out, "not-a-real-key-0123") {
			t.Errorf("exit %d\n%s\nwant 2, naming the file and not the key", exit, out)
		}
	})
	t.Run("a run stopped after a log held the key", func(t *testing.T) {
		out, exit := live(t, "sent not-a-real-key-0123\n", "TEST_DRIVER_ENV=x1.env", "STUB_STOPS=1")
		if exit != 143 || !strings.Contains(out, "X1_API_KEY is in ") || strings.Contains(out, "not-a-real-key-0123") {
			t.Errorf("exit %d\n%s\nwant 143, naming the key's variable", exit, out)
		}
	})
	t.Run("a key file, and a slow test", func(t *testing.T) {
		out, exit := live(t, "--- PASS: TestConformance (900.00s)\n    --- PASS: TestConformance/stuck (335.51s)\n    --- PASS: TestConformance/boot (40.00s)\nok\n", "TEST_DRIVER_ENV=x1.env")
		if exit != 0 || !strings.Contains(out, "slow: TestConformance/stuck took 335s") || strings.Contains(out, "slow: TestConformance took") || strings.Contains(out, "slow: TestConformance/boot") {
			t.Errorf("exit %d\n%s\nwant 0, naming only TestConformance/stuck as slow", exit, out)
		}
	})
	t.Run("each run's e2e pool is its own", func(t *testing.T) {
		// internal/e2e removes every VM of its pool, and the provider's
		// account is shared: a pool of the environment's, or one every run
		// uses, is someone else's too.
		pools := filepath.Join(t.TempDir(), "pools")
		var printed []string
		for range 2 {
			out, exit := live(t, pass("TestConformance/boot"), "TEST_DRIVER_ENV=x1.env", "STUB_POOLS="+pools, "DISCO_VM_E2E_POOL=e2e")
			if exit != 0 {
				t.Fatalf("exit %d\n%s\nwant 0", exit, out)
			}
			m := regexp.MustCompile(`(?m)^e2e pool +(\S+)$`).FindStringSubmatch(out)
			if m == nil {
				t.Fatalf("the output names no e2e pool:\n%s", out)
			}
			printed = append(printed, m[1])
		}
		b, err := os.ReadFile(pools)
		if err != nil {
			t.Fatal(err)
		}
		given := strings.Fields(string(b))
		if !slices.Equal(given, printed) {
			t.Fatalf("internal/e2e was given pools %q, the output named %q", given, printed)
		}
		for _, p := range given {
			if !regexp.MustCompile(`^e2e-[0-9a-f]{8}$`).MatchString(p) {
				t.Errorf("pool %q, want e2e-<8 hex digits>", p)
			}
		}
		if given[0] == given[1] {
			t.Errorf("two runs shared pool %s", given[0])
		}
	})
	t.Run("a key file that isn't there", func(t *testing.T) {
		out, exit := live(t, pass("TestConformance/boot"), "TEST_DRIVER_ENV=missing.env")
		if exit != 2 || !strings.Contains(out, "can't read TEST_DRIVER_ENV") {
			t.Errorf("exit %d\n%s\nwant 2, saying so", exit, out)
		}
	})
	t.Run("no directory for the logs", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "sh", script, "x1") //nolint:gosec // G204: the repository's own script
		cmd.Env = append(os.Environ(), "TEST_DRIVER_LOGS=", "TMPDIR="+filepath.Join(t.TempDir(), "missing"))
		out, err := cmd.CombinedOutput()
		if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), "no directory for the logs") {
			t.Errorf("with no directory for the logs: %v\n%s; want exit 2, saying so", err, out)
		}
	})
}
