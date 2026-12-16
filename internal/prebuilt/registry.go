package prebuilt

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// Registry is Repository, as one caller reaches it.
type Registry struct {
	// Repository is Repository unless a test says otherwise.
	Repository string
	// Auth is the caller's credential; nil is anonymous, as a pull request
	// from a fork has none. Only an authenticated lookup reads a package
	// that does not exist yet as absent: an anonymous one cannot tell it
	// from a private one.
	Auth authn.Authenticator
	// Insecure reaches Repository over plain http, for a test's registry.
	Insecure bool
	// Attempts and Delay are how a retried lookup or pull retries an error:
	// Attempts tries in all, Delay before the second, doubling after each.
	Attempts int
	Delay    time.Duration
	// Log is told each retry.
	Log io.Writer
}

func (r *Registry) repository() string {
	if r.Repository != "" {
		return r.Repository
	}
	return Repository
}

func (r *Registry) ref(a Artifact, key string) (name.Tag, error) {
	var opts []name.Option
	if r.Insecure {
		opts = append(opts, name.Insecure)
	}
	return name.NewTag(r.repository()+":"+a.Tag(key), opts...)
}

func (r *Registry) options(ctx context.Context) []remote.Option {
	auth := r.Auth
	if auth == nil {
		auth = authn.Anonymous
	}
	return []remote.Option{remote.WithContext(ctx), remote.WithAuth(auth)}
}

func (r *Registry) authenticated() bool {
	return r.Auth != nil && r.Auth != authn.Anonymous
}

// Lookup says whether the artifact's tag for key is in the registry. A tag
// is absent when the registry answers that its manifest is unknown, or, to
// an authenticated lookup, that the package does not exist yet. Any other
// answer (a 401 or 403, as an anonymous lookup gets while the package is
// private; a 5xx; a timeout) is an error, never absent.
func (r *Registry) Lookup(ctx context.Context, a Artifact, key string) (bool, error) {
	ref, err := r.ref(a, key)
	if err != nil {
		return false, err
	}
	_, err = remote.Get(ref, r.options(ctx)...)
	if err == nil {
		return true, nil
	}
	if r.unknown(err) {
		return false, nil
	}
	return false, fmt.Errorf("looking up %s: %w", ref, err)
}

// unknown is whether err is the registry saying the manifest, or to an
// authenticated caller the package, is not there.
func (r *Registry) unknown(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) || te.StatusCode != http.StatusNotFound || len(te.Errors) == 0 {
		return false
	}
	for _, d := range te.Errors {
		switch {
		case d.Code == transport.ManifestUnknownErrorCode:
		case d.Code == transport.NameUnknownErrorCode && r.authenticated():
		default:
			return false
		}
	}
	return true
}

// Retry runs f, and again after an error, Attempts tries in all, waiting
// Delay before the second and twice as long before each one after it. It
// returns f's last error.
func (r *Registry) Retry(ctx context.Context, what string, f func() error) error {
	attempts := max(r.Attempts, 1)
	delay := r.Delay
	var err error
	for n := 1; ; n++ {
		if err = f(); err == nil {
			return nil
		}
		if n >= attempts {
			return err
		}
		if r.Log != nil {
			fmt.Fprintf(r.Log, "prebuilt: %s failed (attempt %d of %d): %v; retrying in %s\n", what, n, attempts, err, delay)
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// Pull writes the files of the artifact's image for key into dir, which it
// empties first, and returns the image's digest. The image must be one
// layer, for the artifact's platform. The layer is read to its end, where
// go-containerregistry checks its size and digest against the manifest, and
// a layer that fails the check leaves dir empty.
func (r *Registry) Pull(ctx context.Context, a Artifact, key string) (string, error) {
	t, err := a.target()
	if err != nil {
		return "", err
	}
	ref, err := r.ref(a, key)
	if err != nil {
		return "", err
	}
	img, err := remote.Image(ref, r.options(ctx)...)
	if err != nil {
		return "", fmt.Errorf("pulling %s: %w", ref, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return "", err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return "", fmt.Errorf("pulling %s: %w", ref, err)
	}
	if got := cfg.OS + "/" + cfg.Architecture; got != t.Platforms[0] {
		return "", fmt.Errorf("pulling %s: the image is for %s, not %s", ref, got, t.Platforms[0])
	}
	layers, err := img.Layers()
	if err != nil {
		return "", fmt.Errorf("pulling %s: %w", ref, err)
	}
	if len(layers) != 1 {
		return "", fmt.Errorf("pulling %s: the image has %d layers, not one", ref, len(layers))
	}
	rc, err := layers[0].Uncompressed()
	if err != nil {
		return "", fmt.Errorf("pulling %s: %w", ref, err)
	}
	defer func() { _ = rc.Close() }()
	if err := Empty(a.Dir); err != nil {
		return "", err
	}
	// The tar's end comes before the gzip trailer and the blob's end, and
	// the digest is checked only at the blob's end, so read on to it.
	err = Extract(rc, a.Dir)
	if err == nil {
		_, err = io.Copy(io.Discard, rc)
	}
	if err != nil {
		return "", errors.Join(fmt.Errorf("pulling %s: %w", ref, err), Empty(a.Dir))
	}
	return digest.String(), nil
}

// Push pushes the layer at tarPath, an artifact's files as WriteTar wrote
// them, as the artifact's image for key, unless the tag is there already:
// a tag is written once and never overwritten. It says whether it pushed,
// and the image's digest.
func (r *Registry) Push(ctx context.Context, a Artifact, key, tarPath string) (bool, string, error) {
	t, err := a.target()
	if err != nil {
		return false, "", err
	}
	present, err := r.Lookup(ctx, a, key)
	if err != nil || present {
		return false, "", err
	}
	ref, err := r.ref(a, key)
	if err != nil {
		return false, "", err
	}
	layer, err := tarball.LayerFromFile(tarPath)
	if err != nil {
		return false, "", err
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		return false, "", err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return false, "", err
	}
	cfg = cfg.DeepCopy()
	osName, arch, _ := strings.Cut(t.Platforms[0], "/")
	cfg.OS, cfg.Architecture = osName, arch
	cfg.Config.Labels = map[string]string{"org.opencontainers.image.title": a.Tag(key)}
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		return false, "", err
	}
	if err := remote.Write(ref, img, r.options(ctx)...); err != nil {
		return false, "", fmt.Errorf("pushing %s: %w", ref, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return true, "", err
	}
	return true, digest.String(), nil
}

// WriteTar writes the files under dir, but its record, to w as one layer:
// directories, regular files, and their permission bits, in path order,
// with no owner and no time, so the same files make the same layer.
func WriteTar(dir string, w io.Writer) error {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case rel == ".", rel == RecordName:
			return nil
		case d.IsDir(), d.Type().IsRegular():
			paths = append(paths, rel)
			return nil
		default:
			return fmt.Errorf("%s is not a regular file or a directory", p)
		}
	})
	if err != nil {
		return err
	}
	sort.Strings(paths)
	tw := tar.NewWriter(w)
	for _, rel := range paths {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: rel, Mode: int64(info.Mode().Perm()), ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
		if info.IsDir() {
			hdr.Typeflag, hdr.Name = tar.TypeDir, rel+"/"
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			continue
		}
		hdr.Typeflag, hdr.Size = tar.TypeReg, info.Size()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if err := copyFile(tw, p); err != nil {
			return err
		}
	}
	return tw.Close()
}

func copyFile(w io.Writer, p string) error {
	f, err := os.Open(p) //nolint:gosec // G304: a file of the artifact's directory
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(w, f)
	return err
}

// Extract writes a layer's directories and regular files into dir, with
// their permission bits. A name that leaves dir, a record, or any other
// kind of entry fails it: a prebuilt holds nothing else.
func Extract(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		clean := path.Clean(hdr.Name)
		if !fs.ValidPath(clean) || clean == "." || clean == RecordName || slices.Contains(strings.Split(clean, "/"), "..") {
			return fmt.Errorf("the layer holds %q", hdr.Name)
		}
		name := filepath.FromSlash(clean)
		perm := fs.FileMode(hdr.Mode).Perm() //nolint:gosec // G115: a tar header's mode bits
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr) //nolint:gosec // G110: a layer main pushed, whose size and digest Pull checks at its end
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the layer's %q is not a regular file or a directory", hdr.Name)
		}
	}
}
