package prebuilt

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/registry"
)

const buildPlatform = "linux/amd64"

// newContext writes a build context of two files, one executable, and
// returns an artifact of it whose directory is beside it.
func newContext(t *testing.T) Artifact {
	t.Helper()
	root := t.TempDir()
	ctxDir := filepath.Join(root, "ctx")
	write(t, filepath.Join(ctxDir, "Dockerfile"), "FROM scratch\n", 0o644)
	write(t, filepath.Join(ctxDir, "sub", "run.sh"), "#!/bin/sh\n", 0o755)
	return Artifact{
		Name:   "krun-kernel",
		Dir:    filepath.Join(root, "out"),
		Target: `{"context":"` + filepath.ToSlash(ctxDir) + `","platforms":["linux/amd64"],"args":{"UBUNTU_IMAGE":"u@sha256:1"}}`,
	}
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func key(t *testing.T, a Artifact, platform string) string {
	t.Helper()
	k, err := a.Key(platform)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func contextDir(t *testing.T, a Artifact) string {
	t.Helper()
	tgt, err := a.target()
	if err != nil {
		t.Fatal(err)
	}
	return tgt.Context
}

func TestTheKeyChangesWithEveryInputAndNothingElse(t *testing.T) {
	a := newContext(t)
	base := key(t, a, buildPlatform)
	if again := key(t, a, buildPlatform); again != base {
		t.Fatalf("the same inputs gave %s and %s", base, again)
	}
	dir := contextDir(t, a)

	t.Run("a file's content", func(t *testing.T) {
		write(t, filepath.Join(dir, "Dockerfile"), "FROM scratch\n# a comment\n", 0o644)
		defer write(t, filepath.Join(dir, "Dockerfile"), "FROM scratch\n", 0o644)
		if key(t, a, buildPlatform) == base {
			t.Fatal("a comment added to the Dockerfile left the key as it was")
		}
	})
	t.Run("a new file, tracked or not", func(t *testing.T) {
		p := filepath.Join(dir, "sub", "new.config")
		write(t, p, "x\n", 0o644)
		defer func() { _ = os.Remove(p) }()
		if key(t, a, buildPlatform) == base {
			t.Fatal("a new file left the key as it was")
		}
	})
	t.Run("the executable bit", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows keeps no executable bit; only CI's Linux runners compute a key that is used")
		}
		p := filepath.Join(dir, "sub", "run.sh")
		write(t, p, "#!/bin/sh\n", 0o644)
		defer write(t, p, "#!/bin/sh\n", 0o755)
		if key(t, a, buildPlatform) == base {
			t.Fatal("dropping the executable bit left the key as it was")
		}
	})
	t.Run("the build platform", func(t *testing.T) {
		if key(t, a, "linux/arm64") == base {
			t.Fatal("a cross build has the native build's key")
		}
	})
	t.Run("a build argument", func(t *testing.T) {
		b := a
		b.Target = strings.Replace(a.Target, `"u@sha256:1"`, `"u@sha256:2"`, 1)
		if key(t, b, buildPlatform) == base {
			t.Fatal("another UBUNTU_IMAGE left the key as it was")
		}
	})
	t.Run("the artifact", func(t *testing.T) {
		b := a
		b.Name = "krun-runtime"
		if key(t, b, buildPlatform) == base {
			t.Fatal("two artifacts of one context share a key")
		}
	})
	t.Run("not the other permission bits", func(t *testing.T) {
		p := filepath.Join(dir, "Dockerfile")
		write(t, p, "FROM scratch\n", 0o664)
		defer write(t, p, "FROM scratch\n", 0o644)
		if key(t, a, buildPlatform) != base {
			t.Fatal("a group-writable checkout changed the key")
		}
	})
	t.Run("not where the context is", func(t *testing.T) {
		moved := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.CopyFS(moved, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		files, err := HashFiles(moved)
		if err != nil {
			t.Fatal(err)
		}
		want, err := HashFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		if files != want {
			t.Fatal("the same files elsewhere hash differently")
		}
	})
}

// A named context is an input as the build context is: a file changed in it
// changes the key.
func TestTheKeyChangesWithANamedContextsFiles(t *testing.T) {
	a := newContext(t)
	named := filepath.Join(t.TempDir(), "ubuntu-apt")
	write(t, filepath.Join(named, "setup"), "#!/bin/sh\n", 0o755)
	a.Target = strings.Replace(a.Target, `"platforms"`, `"contexts":{"ubuntu-apt":"`+filepath.ToSlash(named)+`"},"platforms"`, 1)
	base := key(t, a, buildPlatform)
	text, err := a.KeyText(buildPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "\ncontext ubuntu-apt ") {
		t.Fatalf("the key text names no named context:\n%s", text)
	}
	write(t, filepath.Join(named, "setup"), "#!/bin/sh\n# a comment\n", 0o755)
	if key(t, a, buildPlatform) == base {
		t.Fatal("a comment added to a file of a named context left the key as it was")
	}
}

func TestATargetMustNameOneContextAndOnePlatform(t *testing.T) {
	for _, target := range []string{
		`not json`,
		`{"platforms":["linux/amd64"]}`,
		`{"context":"x","platforms":[]}`,
		`{"context":"x","platforms":["linux/amd64","linux/arm64"]}`,
		`{"context":"x","contexts":{"k":"target:krun-kernel"},"platforms":["linux/amd64"]}`,
		`{"context":"x","contexts":{"k":"docker-image://ubuntu"},"platforms":["linux/amd64"]}`,
		`{"context":"x","contexts":{"k":""},"platforms":["linux/amd64"]}`,
	} {
		a := Artifact{Name: "krun-kernel", Dir: "d", Target: target}
		if err := a.Check(); err == nil {
			t.Errorf("%s was taken", target)
		}
	}
	if err := (Artifact{Name: "Krun_Kernel", Dir: "d", Target: `{"context":"x","platforms":["linux/amd64"]}`}).Check(); err == nil {
		t.Error("a name that is no tag's word was taken")
	}
}

// fill writes an artifact's directory as a build would: a runtime's
// executable and a data file, under directories.
func fill(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, "krun", "vmlinux"), "ELF kernel", 0o644)
	write(t, filepath.Join(dir, "bin", "krun-launch"), "launcher", 0o755)
}

func newRegistry(t *testing.T, h http.Handler) *Registry {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Registry{
		Repository: strings.TrimPrefix(srv.URL, "http://") + "/discobox-ai/disco-vm-ci",
		Insecure:   true,
		Attempts:   3,
		Delay:      time.Millisecond,
	}
}

func authenticated(r *Registry) *Registry {
	c := *r
	c.Auth = &authn.Basic{Username: "actor", Password: "token"}
	return &c
}

func TestALookupHasThreeOutcomes(t *testing.T) {
	ctx := context.Background()
	a := newContext(t)
	k := key(t, a, BuildPlatform())

	t.Run("a package that does not exist yet is absent to an authenticated lookup", func(t *testing.T) {
		reg := authenticated(newRegistry(t, registry.New()))
		present, err := reg.Lookup(ctx, a, k)
		if err != nil || present {
			t.Fatalf("Lookup = %v, %v; want absent", present, err)
		}
	})
	t.Run("and an error to an anonymous one", func(t *testing.T) {
		reg := newRegistry(t, registry.New())
		if _, err := reg.Lookup(ctx, a, k); err == nil {
			t.Fatal("an anonymous lookup read NAME_UNKNOWN as absent")
		}
	})
	t.Run("a tag that is not there is absent, and present once pushed", func(t *testing.T) {
		reg := authenticated(newRegistry(t, registry.New()))
		stagePush(t, reg, a, k)
		other := strings.Repeat("0", 64)
		for _, r := range []*Registry{reg, {Repository: reg.Repository, Insecure: true}} {
			present, err := r.Lookup(ctx, a, other)
			if err != nil || present {
				t.Fatalf("Lookup of another key = %v, %v; want absent", present, err)
			}
			present, err = r.Lookup(ctx, a, k)
			if err != nil || !present {
				t.Fatalf("Lookup of the pushed key = %v, %v; want present", present, err)
			}
		}
	})
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run("a "+http.StatusText(status)+" is an error", func(t *testing.T) {
			reg := authenticated(newRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED","message":"no"}]}`)
			})))
			if _, err := reg.Lookup(ctx, a, k); err == nil {
				t.Fatalf("a %d was read as an answer", status)
			}
		})
	}
	t.Run("a 404 that names no code is an error", func(t *testing.T) {
		reg := authenticated(newRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})))
		if _, err := reg.Lookup(ctx, a, k); err == nil {
			t.Fatal("a bare 404 was read as absent")
		}
	})
}

// stagePush fills the artifact's directory, records it built, stages it, and
// pushes it.
func stagePush(t *testing.T, reg *Registry, a Artifact, k string) {
	t.Helper()
	if err := Empty(a.Dir); err != nil {
		t.Fatal(err)
	}
	fill(t, a.Dir)
	if err := Built(a, io.Discard); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(t.TempDir(), "stage")
	if err := Stage(Plan{Steps: []Step{{Artifact: a.Name, Key: k, Outcome: OutcomeBuild}}}, []Artifact{a}, stage); err != nil {
		t.Fatal(err)
	}
	if err := PushStaged(context.Background(), reg, []Artifact{a}, stage, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestWhatBootBuiltIsPushedOnceAndPulledAsItWas(t *testing.T) {
	ctx := context.Background()
	a := newContext(t)
	k := key(t, a, BuildPlatform())
	reg := authenticated(newRegistry(t, registry.New()))
	stagePush(t, reg, a, k)

	// A second push of the key finds it and writes nothing.
	tarPath := filepath.Join(t.TempDir(), "other.tar")
	other := t.TempDir()
	write(t, filepath.Join(other, "krun", "vmlinux"), "another kernel", 0o644)
	if err := writeTarFile(other, tarPath); err != nil {
		t.Fatal(err)
	}
	pushed, _, err := reg.Push(ctx, a, k, tarPath)
	if err != nil || pushed {
		t.Fatalf("a second push of the key = %v, %v; want nothing pushed", pushed, err)
	}

	// Anonymous, as a fork's pull request pulls it.
	anon := &Registry{Repository: reg.Repository, Insecure: true, Attempts: 1}
	write(t, filepath.Join(a.Dir, "stale"), "from an older key", 0o644)
	built, err := Take(ctx, anon, a, ModeLookup, nil, io.Discard)
	if err != nil || built {
		t.Fatalf("Take = %v, %v; want pulled", built, err)
	}
	if _, err := os.Stat(filepath.Join(a.Dir, "stale")); !os.IsNotExist(err) {
		t.Fatal("a file of an older key stayed beside the pulled one")
	}
	data, err := os.ReadFile(filepath.Join(a.Dir, "krun", "vmlinux"))
	if err != nil || string(data) != "ELF kernel" {
		t.Fatalf("krun/vmlinux = %q, %v; want the first push's", data, err)
	}
	info, err := os.Stat(filepath.Join(a.Dir, "bin", "krun-launch"))
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0) {
		t.Fatalf("bin/krun-launch = %v, %v; want it executable", info, err)
	}
	r, err := CheckCurrent(a, k)
	if err != nil || r.How != HowPulled || !strings.HasPrefix(r.Digest, "sha256:") {
		t.Fatalf("the record = %+v, %v; want pulled with its digest", r, err)
	}
}

// tampering serves h, except that once on is set it changes the
// modification time in the header of each gzip blob it serves. The blob
// keeps its size, and inflates to the same files with a good CRC, so only
// its digest tells it from the blob that was pushed.
func tampering(h http.Handler, on *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		if on.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") && len(body) > 10 && bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
			body = bytes.Clone(body)
			body[4] ^= 0xff
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

func TestALayerItsDigestDoesNotNameIsNotTaken(t *testing.T) {
	ctx := context.Background()
	a := newContext(t)
	k := key(t, a, BuildPlatform())
	var on atomic.Bool
	reg := authenticated(newRegistry(t, tampering(registry.New(), &on)))
	stagePush(t, reg, a, k)
	on.Store(true)

	// go-containerregistry's verify.Error is internal, so its message is
	// what tells the digest check from any other failure.
	if _, err := reg.Pull(ctx, a, k); err == nil || !strings.Contains(err.Error(), "error verifying sha256 checksum") {
		t.Fatalf("Pull = %v; want the digest check's error", err)
	}
	entries, err := os.ReadDir(a.Dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("after the refused pull the directory holds %v, %v; want it empty", entries, err)
	}

	var log bytes.Buffer
	reg.Attempts = 1
	built, err := Take(ctx, reg, a, ModeLookup, nil, &log)
	if err != nil || !built {
		t.Fatalf("Take = %v, %v; want a build", built, err)
	}
	if !strings.Contains(log.String(), "building from source: the pull kept failing") {
		t.Fatalf("the log says %q; want the failed pull named", log.String())
	}
	if entries, err := os.ReadDir(a.Dir); err != nil || len(entries) != 0 {
		t.Fatalf("a directory to build holds %v, %v; want it empty", entries, err)
	}

	plan := &Plan{Steps: []Step{{Artifact: a.Name, Key: k, Outcome: OutcomePull}}}
	if _, err := Take(ctx, reg, a, ModePlan, plan, io.Discard); err == nil {
		t.Fatal("under a plan, a layer that is not its digest was taken")
	}
}

func TestTakeBuildsFromSourceUnlessItMayPull(t *testing.T) {
	ctx := context.Background()
	a := newContext(t)
	k := key(t, a, BuildPlatform())
	reg := authenticated(newRegistry(t, registry.New()))
	stagePush(t, reg, a, k)

	t.Run("pulling is off", func(t *testing.T) {
		built, err := Take(ctx, reg, a, ModeBuild, nil, io.Discard)
		if err != nil || !built {
			t.Fatalf("Take = %v, %v; want a build", built, err)
		}
		if _, err := ReadRecord(a.Dir); err == nil {
			t.Fatal("a directory to build holds a record")
		}
	})
	t.Run("no prebuilt of the key", func(t *testing.T) {
		b := a
		b.Target = strings.Replace(a.Target, `"u@sha256:1"`, `"u@sha256:2"`, 1)
		built, err := Take(ctx, reg, b, ModeLookup, nil, io.Discard)
		if err != nil || !built {
			t.Fatalf("Take = %v, %v; want a build", built, err)
		}
	})
	t.Run("a registry that keeps failing", func(t *testing.T) {
		failing := authenticated(newRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})))
		failing.Attempts = 2
		var log bytes.Buffer
		failing.Log = &log
		built, err := Take(ctx, failing, a, ModeLookup, nil, &log)
		if err != nil || !built {
			t.Fatalf("Take = %v, %v; want a build", built, err)
		}
		if !strings.Contains(log.String(), "attempt 1 of 2") || !strings.Contains(log.String(), "building from source: the lookup kept failing") {
			t.Fatalf("the log says %q; want the retry and the fallback named", log.String())
		}
	})
	t.Run("an unknown mode", func(t *testing.T) {
		if _, err := Take(ctx, reg, a, "always", nil, io.Discard); err == nil {
			t.Fatal("PREBUILT=always was taken")
		}
	})
}

func TestUnderAPlanTakeDoesWhatBootDecided(t *testing.T) {
	ctx := context.Background()
	a := newContext(t)
	k := key(t, a, BuildPlatform())
	reg := authenticated(newRegistry(t, registry.New()))

	p, err := MakePlan(ctx, reg, []Artifact{a}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Builds(); len(got) != 1 || got[0] != a.Name {
		t.Fatalf("the plan of an empty package builds %v", got)
	}
	built, err := Take(ctx, reg, a, ModePlan, &p, io.Discard)
	if err != nil || !built {
		t.Fatalf("Take = %v, %v; want a build", built, err)
	}

	stagePush(t, reg, a, k)
	p, err = MakePlan(ctx, reg, []Artifact{a}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Builds(); len(got) != 0 {
		t.Fatalf("the plan of a pushed key builds %v", got)
	}
	built, err = Take(ctx, reg, a, ModePlan, &p, io.Discard)
	if err != nil || built {
		t.Fatalf("Take = %v, %v; want pulled", built, err)
	}

	all, err := MakePlan(ctx, &Registry{Repository: "unreachable.invalid/x"}, []Artifact{a}, true)
	if err != nil || len(all.Builds()) != 1 {
		t.Fatalf("the weekly plan = %+v, %v; want a build with no lookup", all, err)
	}

	t.Run("a pull that fails fails, with no build to fall back on", func(t *testing.T) {
		gone := &Registry{Repository: reg.Repository + "-gone", Insecure: true, Attempts: 1}
		if _, err := Take(ctx, gone, a, ModePlan, &p, io.Discard); err == nil {
			t.Fatal("a failed pull under the plan was taken")
		}
	})
	t.Run("a plan of another key is refused", func(t *testing.T) {
		stale := Plan{Steps: []Step{{Artifact: a.Name, Key: strings.Repeat("0", 64), Outcome: OutcomeBuild}}}
		if _, err := Take(ctx, reg, a, ModePlan, &stale, io.Discard); err == nil {
			t.Fatal("a plan of another key was taken")
		}
	})
	t.Run("an error is never read as absent", func(t *testing.T) {
		failing := authenticated(newRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})))
		if _, err := MakePlan(ctx, failing, []Artifact{a}, false); err == nil {
			t.Fatal("a failing registry made a plan")
		}
	})
}

func TestADirectoryOfAnotherKeyIsRefused(t *testing.T) {
	a := newContext(t)
	if err := Empty(a.Dir); err != nil {
		t.Fatal(err)
	}
	k := key(t, a, BuildPlatform())
	if _, err := CheckCurrent(a, k); err == nil {
		t.Fatal("a directory with no record was taken")
	}
	if err := Built(a, io.Discard); err == nil {
		t.Fatal("an empty directory was recorded built")
	}
	fill(t, a.Dir)
	if err := Built(a, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckCurrent(a, k); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(contextDir(t, a), "Dockerfile"), "FROM scratch\n# changed\n", 0o644)
	if _, err := CheckCurrent(a, key(t, a, BuildPlatform())); err == nil {
		t.Fatal("a build of the older key was taken as current")
	}
	stage := filepath.Join(t.TempDir(), "stage")
	newKey := key(t, a, BuildPlatform())
	if err := Stage(Plan{Steps: []Step{{Artifact: a.Name, Key: newKey, Outcome: OutcomeBuild}}}, []Artifact{a}, stage); err == nil {
		t.Fatal("a build of the older key was staged as the new one")
	}
}

func TestPushRefusesALayerOfAnotherKey(t *testing.T) {
	ctx := context.Background()
	a := newContext(t)
	k := key(t, a, BuildPlatform())
	if err := Empty(a.Dir); err != nil {
		t.Fatal(err)
	}
	fill(t, a.Dir)
	if err := Built(a, io.Discard); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(t.TempDir(), "stage")
	if err := Stage(Plan{Steps: []Step{{Artifact: a.Name, Key: k, Outcome: OutcomeBuild}}}, []Artifact{a}, stage); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(contextDir(t, a), "Dockerfile"), "FROM scratch\n# changed\n", 0o644)
	reg := authenticated(newRegistry(t, registry.New()))
	if err := PushStaged(ctx, reg, []Artifact{a}, stage, io.Discard); err == nil {
		t.Fatal("a layer of another key was pushed")
	}
}

func TestTheLayerIsTheFilesAlone(t *testing.T) {
	dir := t.TempDir()
	fill(t, dir)
	if err := WriteRecord(dir, Record{Artifact: "krun-kernel", Key: "k", How: HowBuilt}); err != nil {
		t.Fatal(err)
	}
	var first, second bytes.Buffer
	if err := WriteTar(dir, &first); err != nil {
		t.Fatal(err)
	}
	if err := WriteTar(dir, &second); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) {
		t.Fatal("the same files made two layers")
	}
	tr := tar.NewReader(&first)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
		if hdr.Uid != 0 || hdr.Gid != 0 || !hdr.ModTime.Equal(time.Unix(0, 0)) {
			t.Errorf("%s has an owner or a time: %+v", hdr.Name, hdr)
		}
	}
	want := "bin/ bin/krun-launch krun/ krun/vmlinux"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("the layer holds %s; want %s", got, want)
	}
}

func TestExtractRefusesWhatAPrebuiltDoesNotHold(t *testing.T) {
	for name, hdr := range map[string]tar.Header{
		"a name that leaves the directory": {Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644},
		"an absolute name":                 {Name: "/etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644},
		"a link":                           {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
		"a record":                         {Name: RecordName, Typeflag: tar.TypeReg, Mode: 0o644},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			if err := tw.WriteHeader(&hdr); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := Extract(&buf, t.TempDir()); err == nil {
				t.Fatalf("%s was extracted", hdr.Name)
			}
		})
	}
}
