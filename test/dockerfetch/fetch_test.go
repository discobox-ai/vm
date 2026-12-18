// Package dockerfetch_test checks that every curl download in disco-vm's
// Dockerfiles rides out a dropped connection: each curl a Dockerfile runs is
// run, with its own flags, against a server that drops its first connection.
// A curl it cannot run fails it. See "Downloads retry" in the root DESIGN.md.
package dockerfetch_test

import (
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// dropFirst reads the first connection's TLS ClientHello and closes it, which
// curl reports as exit 35, as CI saw it (vm#380).
type dropFirst struct {
	net.Listener
	dropped atomic.Bool
}

func (l *dropFirst) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil && l.dropped.CompareAndSwap(false, true) {
		_, _ = c.Read(make([]byte, 16<<10))
		_ = c.Close()
		return l.Listener.Accept()
	}
	return c, err
}

// curlWord is curl named as a word: a command, an argument, or a package.
// libcurl4 or curl.tar.gz is not it.
var curlWord = regexp.MustCompile(`(^|[^A-Za-z0-9_.-])curl([^A-Za-z0-9_.-]|$)`)

// lead is what may come before a command in a segment: RUN and its
// options, and the shell's keywords.
var lead = regexp.MustCompile(`^(?:(?:RUN|then|do|else|elif|if|while|until|!|\{)\s+|--\S+\s+)+`)

// segments splits a Dockerfile's text into the simple commands its shell
// would run, as Docker and the shell read it: comment lines dropped first,
// then continuation lines joined, then the text cut at every newline, ";",
// "&", "|", "(" and ")" outside quotes, and a "#" that starts a word outside
// quotes read as a comment to the end of its line. It reads the whole file,
// not only RUN lines, so a heredoc's body is read too. open is false when a
// quote is never closed, which leaves the rest of the file unread.
func segments(text string) (out []string, open bool) {
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines = append(lines, line)
		}
	}
	var cur strings.Builder
	var quote rune
	comment, wordStart := false, true
	flush := func() {
		if seg := strings.TrimSpace(cur.String()); seg != "" {
			out = append(out, seg)
		}
		cur.Reset()
	}
	for _, r := range strings.ReplaceAll(strings.Join(lines, "\n"), "\\\n", " ") {
		switch {
		case comment:
			if r == '\n' {
				comment, wordStart = false, true
				flush()
			}
			continue
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '#' && wordStart:
			comment = true
			continue
		case r == '"' || r == '\'':
			quote = r
		case strings.ContainsRune("\n;&|()", r):
			flush()
			wordStart = true
			continue
		}
		cur.WriteRune(r)
		wordStart = quote == 0 && (r == ' ' || r == '\t')
	}
	flush()
	return out, quote == 0
}

// curlCommands returns each curl command in a Dockerfile's text, and each
// segment that names curl other than as a command or as a package that
// apt-get-retry installs: behind a wrapper (timeout curl), in a RUN's exec
// form, or anything else, and a quote never closed, which hides the rest of
// the file. The test fails on a refused one rather than passing it unrun.
func curlCommands(text string) (cmds, refused []string) {
	segs, closed := segments(text)
	if !closed {
		refused = append(refused, "a quote never closed: "+segs[len(segs)-1])
	}
	for _, seg := range segs {
		if !curlWord.MatchString(seg) {
			continue
		}
		cmd := lead.ReplaceAllString(seg, "")
		switch {
		case strings.HasPrefix(cmd, "curl "):
			cmds = append(cmds, cmd)
		case strings.HasPrefix(cmd, "apt-get-retry install "):
		default:
			refused = append(refused, seg)
		}
	}
	return cmds, refused
}

func TestCurlCommandsFindsEveryForm(t *testing.T) {
	text := `FROM x
# curl -fsSL https://commented.example
RUN curl -fsSL --retry 3 -o a "https://a.example/a?x=1&y=2" \
    && tar xf a
RUN if [ -n "$X" ]; then curl -o b https://b.example; fi
RUN for f in c d; do curl -o "$f" "https://c.example/$f"; done
RUN --mount=type=cache,target=/c set -eux; \
    apt-get-retry install -y ca-certificates curl libcurl4 gcc; \
    x=$(curl -s https://d.example); cp curl.tar.gz /tmp
RUN <<EOF
curl -o e https://e.example
EOF
RUN apt-get-retry install -y foo \
# we don't need bar
    && curl -o h https://h.example/#top # it's the last one
RUN timeout 60 curl -o f https://f.example
RUN ["curl", "-o", "g", "https://g.example"]
`
	cmds, refused := curlCommands(text)
	want := []string{
		`curl -fsSL --retry 3 -o a "https://a.example/a?x=1&y=2"`,
		`curl -o b https://b.example`,
		`curl -o "$f" "https://c.example/$f"`,
		`curl -s https://d.example`,
		`curl -o e https://e.example`,
		`curl -o h https://h.example/#top`,
	}
	if got := strings.Join(cmds, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	wantRefused := []string{
		`RUN timeout 60 curl -o f https://f.example`,
		`RUN ["curl", "-o", "g", "https://g.example"]`,
	}
	if got := strings.Join(refused, "\n"); got != strings.Join(wantRefused, "\n") {
		t.Errorf("refused:\n%s\nwant:\n%s", got, strings.Join(wantRefused, "\n"))
	}

	// A quote never closed hides the rest of the file, curl included.
	cmds, refused = curlCommands("RUN echo don't\nRUN curl -o i https://i.example\n")
	if len(cmds) != 0 || len(refused) == 0 || !strings.HasPrefix(refused[0], "a quote never closed: ") {
		t.Errorf("an open quote: commands %q, refused %q; want none, and the quote refused", cmds, refused)
	}
}

// downloads returns every curl command in every Dockerfile under root, by
// slash-separated path. A curl it cannot run fails the test.
func downloads(t *testing.T, root string) map[string][]string {
	t.Helper()
	found := map[string][]string{}
	tree := os.DirFS(root)
	err := fs.WalkDir(tree, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "build", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "Dockerfile" && !strings.HasPrefix(d.Name(), "Dockerfile.") && !strings.HasSuffix(d.Name(), ".Dockerfile") {
			return nil
		}
		raw, err := fs.ReadFile(tree, path)
		if err != nil {
			return err
		}
		cmds, refused := curlCommands(string(raw))
		for _, seg := range refused {
			t.Errorf("%s: curl in a form this test cannot run; run it as a command of its own, or teach the test: %s", path, seg)
		}
		found[path] = cmds
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestEveryDockerfileDownloadSurvivesADroppedConnection(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the downloads run in Linux image builds")
	}
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("no curl")
	}
	found := downloads(t, filepath.Join("..", ".."))
	// The krun runtime's and kernel's source downloads, at least: a parser
	// that finds none proves nothing.
	for _, want := range []string{
		"pkg/machine/libkrun/runtime/Dockerfile",
		"pkg/guest/linux/krun-kernel/Dockerfile",
	} {
		if len(found[want]) < 2 {
			t.Fatalf("found %d downloads in %s, want 2: %q", len(found[want]), want, found[want])
		}
	}

	for file, cmds := range found {
		for _, cmd := range cmds {
			t.Run(file+"/"+cmd, func(t *testing.T) {
				l := &dropFirst{}
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "source")
				}))
				l.Listener = srv.Listener
				srv.Listener = l
				srv.StartTLS()
				defer srv.Close()

				// curl keeps the step's own flags; only each URL's host is
				// the test server's. -q, first, skips any .curlrc.
				bin := t.TempDir()
				stub := "#!/bin/bash\nargs=()\nfor a; do\n" +
					"  [[ $a =~ ^https?://[^/]+(.*)$ ]] && a=" + srv.URL + "${BASH_REMATCH[1]}\n" +
					"  args+=(\"$a\")\ndone\nexec " + curl + " -q -k --noproxy '*' \"${args[@]}\"\n"
				if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
				run := exec.CommandContext(t.Context(), "sh", "-ec", cmd)
				run.Dir = t.TempDir()
				run.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
				if out, err := run.CombinedOutput(); err != nil {
					t.Fatalf("one dropped connection failed the download: %v\n%s", err, out)
				}
				if !l.dropped.Load() {
					t.Fatal("the download never reached the test server")
				}
			})
		}
	}
}
