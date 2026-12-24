package app

// What a cache volume, a mirror or a redirect that nobody vouches for must not
// be able to do.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/image"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/cloud-boot/guest-init/internal/config"
)

// write seeds one file of a volume.
func write(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// seeded is a directory that passes for a cache: its ownership marker is there.
func seeded(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "guest-init-cache"), nil)
	return dir
}

// Junk that a pre-seeded pin file names must not keep the configured image out.
func TestPinnedJunkDoesNotBlockTheConfiguredImage(t *testing.T) {
	r := newRegistry(t)
	art := r.push(blob('a', 400<<10), image.MediaTypeWasmLayer)
	junk := blob('z', int(mib))
	// named after its content, or not
	honest, lying := image.FromBytes(junk).Encoded(), strings.Repeat("e", 64)
	other := strings.Repeat("d", 64)
	man := art.manifest.Encoded()
	for name, c := range map[string]struct{ blob, pins string }{
		"under another image":      {lying, `{"Current":{"` + other + `":["` + lying + `"]}}`},
		"under the configured one": {honest, `{"Current":{"` + man + `":["` + honest + `"]}}`},
		"as the previous one":      {honest, `{"Previous":{"` + other + `":["` + honest + `"]}}`},
		"listed as an image":       {honest, `{"Current":["` + honest + `"],"Previous":["` + honest + `"]}`},
		"listed and not its name":  {lying, `{"Current":["` + lying + `"],"Previous":["` + lying + `"]}`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := seeded(t)
			write(t, filepath.Join(dir, "blobs", "sha256", c.blob), junk)
			write(t, filepath.Join(dir, "pins.json"), []byte(c.pins))
			if err := boot(t, dir, art); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A previous image is kept when there is room, and only then: it is named by
// the volume, which may name anything, here a sound image that fills the cache.
func TestForgedPreviousImageYieldsToTheConfiguredOne(t *testing.T) {
	r := newRegistry(t)
	forged := r.push(blob('f', 900<<10), image.MediaTypeWasmLayer)
	art := r.push(blob('a', 400<<10), image.MediaTypeWasmLayer)
	dir := t.TempDir()
	if err := boot(t, dir, forged); err != nil {
		t.Fatal(err)
	}
	if err := boot(t, dir, art); err != nil {
		t.Fatal(err)
	}
}

// Junk under the name of a blob of the configured image is not what is pinned.
func TestJunkUnderTheNameOfAConfiguredBlob(t *testing.T) {
	r := newRegistry(t)
	art := r.push(blob('a', 400<<10), image.MediaTypeWasmLayer)
	dir := seeded(t)
	write(t, blobPath(dir, art.layer), blob('z', int(mib)))
	if err := boot(t, dir, art); err != nil {
		t.Fatal(err)
	}
}

// A directory that is not a cache of this agent is left as it was.
func TestForeignDirectoryIsRefused(t *testing.T) {
	r := newRegistry(t)
	art := r.push(blob('a', 400<<10), image.MediaTypeWasmLayer)
	b := blob('x', 500<<10)
	for name, files := range map[string][]string{
		"a layout":    {blobPath("", image.FromBytes(b)), filepath.Join("tmp", "work", "precious")},
		"one file":    {"notes"},
		"a lost file": {filepath.Join("lost", "found")},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range files {
				write(t, filepath.Join(dir, f), b)
			}
			c, err := OpenCache(dir, mib, t.Logf)
			if err == nil {
				_, err = Pull(context.Background(), c, art.app)
				c.Close()
				t.Errorf("adopted (pull: %v)", err)
			} else if !strings.Contains(err.Error(), "guest-init-cache") {
				t.Errorf("got %v, want the missing marker", err)
			}
			for _, f := range files {
				if _, err := os.Lstat(filepath.Join(dir, f)); err != nil {
					t.Errorf("foreign file gone: %v", err)
				}
			}
		})
	}
}

// An empty directory, or the root of a fresh ext file system, becomes a cache,
// and stays one.
func TestNewCacheDirectoryIsMarked(t *testing.T) {
	for _, pre := range []string{"", "lost+found"} {
		dir := t.TempDir()
		if pre != "" {
			if err := os.Mkdir(filepath.Join(dir, pre), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			open(t, dir, mib).Close()
		}
		if fi, err := os.Lstat(filepath.Join(dir, "guest-init-cache")); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("marker after %q: %v %v", pre, fi, err)
		}
	}
}

// The marker is a plain file, nothing else stands for it.
func TestMarkerThatIsNoFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "guest-init-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if c, err := OpenCache(dir, mib, t.Logf); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		if err == nil {
			c.Close()
		}
		t.Fatalf("got %v", err)
	}
}

// hanging is a mirror that accepts and never answers.
func hanging(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// A mirror that never answers takes its share of the time of an app, not all of
// it: with two of them the registry is still asked in time.
func TestSlowMirrorsLeaveTimeForTheRegistry(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	a := art.app
	a.Mirrors = []string{hanging(t), hanging(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if _, err := Pull(ctx, open(t, t.TempDir(), mib), a); err != nil {
		t.Fatal(err)
	}
}

// A redirect from https to plain http is not followed, for any request.
func TestRedirectFromHTTPSToHTTPIsRefused(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	plain := newRegistry(t)
	plain.push(module(t, "hello"), image.MediaTypeWasmLayer)
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, plain.URL+req.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer mirror.Close()
	set(t, &http.DefaultTransport, mirror.Client().Transport)
	a := art.app
	a.Mirrors = []string{mirror.URL}
	pull(t, open(t, t.TempDir(), mib), a)
	if n := plain.requests(); n != 0 {
		t.Fatalf("%d requests followed the redirect to http", n)
	}
	if r.requests() == 0 {
		t.Fatal("the registry was not asked")
	}
}

// The log does not say which hosts the credentials file has.
func TestCredentialsErrorDoesNotNameTheHost(t *testing.T) {
	p := secret(t, `{"auths":{"private.example":{"auth":"!"}}}`)
	if _, err := loadCredentials(p); err == nil || strings.Contains(err.Error(), "private.example") {
		t.Fatalf("got %v", err)
	}
}

// Compilation stops with the context only when wazero is given workers.
func TestCompilationIsInterruptible(t *testing.T) {
	workers := 0
	set(t, &instantiate, func(r wazero.Runtime, ctx context.Context, b []byte, mc wazero.ModuleConfig) (api.Module, error) {
		workers = experimental.GetCompilationWorkers(ctx)
		return r.InstantiateWithConfig(ctx, b, mc)
	})
	if err := Run(context.Background(), config.App{Name: "t"}, module(t, "exit0"), io.Discard); err != nil || workers < 2 {
		t.Fatalf("workers %d, %v", workers, err)
	}
}

// An image is what its documents name, each blob sound, an index one level down.
func TestPinnedFollowsTheDocumentsOfAnImage(t *testing.T) {
	dir := seeded(t)
	c := open(t, dir, 64*mib)
	add := func(s string) string {
		d, err := put(c, s)
		if err != nil {
			t.Fatal(err)
		}
		return d.Encoded()
	}
	ref := func(h string) string { return `{"digest":"sha256:` + h + `"}` }
	config, layer, loose, deep := add("config"), add("layer"), add("loose"), add("deep")
	manifest := add(`{"config":` + ref(config) + `,"layers":[` + ref(layer) + `,` + ref(layer) + `]}`)
	// An index inside the index: its manifests are one level too far.
	beyond := add(`{"layers":[` + ref(deep) + `]}`)
	nested := add(`{"manifests":[` + ref(beyond) + `]}`)
	absent := strings.Repeat("a", 64)
	index := add(`{"manifests":[` + ref(manifest) + `,` + ref(manifest) + `,` + ref(nested) + `,` + ref(absent) + `]}`)
	long := add(`{"layers":[` + ref(loose) + `],"x":"` + strings.Repeat("x", int(image.DefaultLimits.MaxManifestBytes)) + `"}`)
	garbage := add("not a document")
	folder := strings.Repeat("f", 64)
	if err := os.Mkdir(filepath.Join(dir, "blobs", "sha256", folder), 0o700); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = open(t, dir, 64*mib) // nothing used yet
	got := c.pinned([]string{index, long, garbage, folder, "../../" + pinsFile})
	want := []string{index, manifest, nested, config, layer, long, garbage}
	for _, h := range want {
		if !got[h] {
			t.Errorf("%s not kept", h)
		}
	}
	if len(got) != len(want) {
		t.Errorf("kept %d blobs, want %d: %v", len(got), len(want), got)
	}
}

// Without a deadline a mirror still gets a bounded time; the registry, asked
// last, gets all of it.
func TestSourceContext(t *testing.T) {
	set(t, &mirrorTimeout, time.Minute)
	left := func(ctx context.Context, n int) time.Duration {
		sctx, cancel := sourceContext(ctx, n)
		defer cancel()
		end, ok := sctx.Deadline()
		if !ok {
			return 0
		}
		return time.Until(end)
	}
	about := func(got, want time.Duration) bool { return got <= want && got > want-10*time.Second }
	bg := context.Background()
	if got := left(bg, 1); got != 0 {
		t.Errorf("registry bounded: %v", got)
	}
	if got := left(bg, 2); !about(got, time.Minute) {
		t.Errorf("mirror without a deadline: %v", got)
	}
	ctx, cancel := context.WithTimeout(bg, 90*time.Second)
	defer cancel()
	if got := left(ctx, 3); !about(got, 30*time.Second) {
		t.Errorf("share of the time: %v", got)
	}
	if got := left(ctx, 1); !about(got, 90*time.Second) {
		t.Errorf("registry: %v", got)
	}
	long, stop := context.WithTimeout(bg, time.Hour)
	defer stop()
	if got := left(long, 2); !about(got, time.Minute) {
		t.Errorf("mirror with time to spare: %v", got)
	}
}

// A mirror that never answers does not keep an app without a deadline waiting.
func TestHangingMirrorIsAbandonedWithoutADeadline(t *testing.T) {
	set(t, &mirrorTimeout, 200*time.Millisecond)
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	a := art.app
	a.Mirrors = []string{hanging(t)}
	pull(t, open(t, t.TempDir(), mib), a)
}

type answered struct{}

func (answered) RoundTrip(*http.Request) (*http.Response, error) { return &http.Response{}, nil }

// Only the step from https to http is refused.
func TestNoDowngrade(t *testing.T) {
	req := func(url string) *http.Request {
		return httptest.NewRequest(http.MethodGet, url, nil)
	}
	for _, c := range []struct {
		from, to string
		ok       bool
	}{
		{"", "http://a/", true},
		{"", "https://a/", true},
		{"http://a/", "http://b/", true},
		{"http://a/", "https://b/", true},
		{"https://a/", "https://b/", true},
		{"https://a/", "http://a/", false},
	} {
		to := req(c.to)
		if c.from != "" {
			to.Response = &http.Response{Request: req(c.from)}
		}
		if _, err := (noDowngrade{answered{}}).RoundTrip(to); (err == nil) != c.ok {
			t.Errorf("%q to %q: %v", c.from, c.to, err)
		}
	}
}

// What is opened must be the file that was looked at.
func TestOpenSameRefusesAnotherFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	write(t, a, []byte("a"))
	write(t, b, []byte("b"))
	stat := func(p string) os.FileInfo {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		os.SameFile(fi, fi) // as openSecret does, for Windows
		return fi
	}
	f, err := openSame(a, stat(a))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for name, c := range map[string]struct {
		p      string
		before os.FileInfo
	}{
		"another file": {a, stat(b)},
		"no file":      {dir, stat(dir)},
	} {
		if f, err := openSame(c.p, c.before); err == nil {
			f.Close()
			t.Errorf("%s: opened", name)
		}
	}
	if _, err := openSame(filepath.Join(dir, "none"), stat(a)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

// opens counts the files opened, by name.
type opens struct {
	dirFS
	n map[string]int
}

func (o opens) Open(name string) (file, error) {
	o.n[name]++
	return o.dirFS.Open(name)
}

// However often the documents name it, a blob that does not verify is hashed
// once: the volume cannot multiply the cost of an eviction.
func TestPinnedChecksABlobOnce(t *testing.T) {
	seen := map[string]int{}
	real := openRoot
	set(t, &openRoot, func(dir string) (dirFS, error) {
		r, err := real(dir)
		return opens{r, seen}, err
	})
	dir := seeded(t)
	c := open(t, dir, mib)
	junk := strings.Repeat("e", 64)
	ref := `{"digest":"sha256:` + junk + `"}`
	manifest, err := put(c, `{"layers":[`+ref+`,`+ref+`,`+ref+`]}`)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "blobs", "sha256", junk), []byte("junk"))
	c.pinned([]string{manifest.Encoded()})
	if n := seen[blobDir+"/"+junk]; n != 1 {
		t.Fatalf("opened %d times", n)
	}
}

// What comes with a failure to open a manifest is not read.
func TestPinnedDoesNotReadAManifestItCouldNotOpen(t *testing.T) {
	f := faulty(t)
	dir := seeded(t)
	c := open(t, dir, mib)
	layer, err := put(c, "layer")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := put(c, `{"layers":[{"digest":"sha256:`+layer.Encoded()+`"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = open(t, dir, mib)
	if !c.HasBlob(manifest.Encoded()) {
		t.Fatal("no manifest")
	}
	f["open "+blobDir+"/"+manifest.Encoded()] = true
	if c.pinned([]string{manifest.Encoded()})[layer.Encoded()] {
		t.Fatal("the layer of an unread manifest is pinned")
	}
}

// What the configured image needs is not given up: a blob that does not fit
// beside it is refused.
func TestBlobThatDoesNotFitBesideTheConfiguredImageIsRefused(t *testing.T) {
	r := newRegistry(t)
	art := r.push(blob('a', 400<<10), image.MediaTypeWasmLayer)
	dir := t.TempDir()
	if err := boot(t, dir, art); err != nil {
		t.Fatal(err)
	}
	c := open(t, dir, mib)
	if err := c.Configure([]string{art.manifest.Encoded()}); err != nil {
		t.Fatal(err)
	}
	if _, err := put(c, string(blob('y', 700<<10))); !errors.Is(err, ErrQuota) {
		t.Fatalf("got %v, want ErrQuota", err)
	}
	if !c.HasBlob(art.layer.Encoded()) {
		t.Fatal("the configured image was evicted")
	}
}
