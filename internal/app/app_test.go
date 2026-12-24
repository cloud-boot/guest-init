package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/image"

	"github.com/cloud-boot/guest-init/internal/config"
)

const mib = int64(1) << 20

func open(t testing.TB, dir string, max int64) *Cache {
	t.Helper()
	c, err := OpenCache(dir, max, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func blobPath(dir string, d image.Digest) string {
	return filepath.Join(dir, "blobs", "sha256", d.Encoded())
}

func pull(t testing.TB, c *Cache, a config.App) []byte {
	t.Helper()
	b, err := Pull(context.Background(), c, a)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestModulesAreCurrent rebuilds the committed modules from their source.
func TestModulesAreCurrent(t *testing.T) {
	tool, err := exec.LookPath("wat2wasm")
	if err != nil {
		t.Skip("wat2wasm is not installed")
	}
	for _, n := range []string{"hello", "exit0", "exit3", "spin"} {
		out := filepath.Join(t.TempDir(), n)
		if msg, err := exec.Command(tool, "testdata/"+n+".wat", "-o", out).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", n, err, msg)
		}
		got, err := os.ReadFile(out)
		if err != nil || !bytes.Equal(got, module(t, n)) {
			t.Errorf("testdata/%s.wasm is not what %s.wat builds (%v)", n, n, err)
		}
	}
}

func TestPullThenRunThenRegistryDown(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	art.app.Args = []string{"--greet", "world"}
	art.app.Env = map[string]string{"B": "2", "A": "1"}
	dir := t.TempDir()

	for boot := range 2 {
		var out bytes.Buffer
		m := &Manager{Logf: t.Logf, Output: func(name string, fn func(io.Writer) error) error {
			if name != "hello" {
				t.Errorf("log name %q", name)
			}
			return fn(&out)
		}}
		c := &config.Config{Apps: []config.App{art.app}, CacheDir: dir, CacheMaxBytes: mib}
		if err := m.RunApps(context.Background(), c); err != nil {
			t.Fatalf("boot %d: %v", boot, err)
		}
		want := "hello\nhello\x00--greet\x00world\x00A=1\x00B=2\x00"
		if out.String() != want {
			t.Fatalf("boot %d: output %q, want %q", boot, out.String(), want)
		}
		if boot == 0 {
			if r.requests() == 0 {
				t.Fatal("the first boot did not use the registry")
			}
			r.Close() // the second boot has no registry
		}
	}
}

func TestCorruptedBlobIsFetchedAgain(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	dir := t.TempDir()
	pull(t, open(t, dir, mib), art.app)
	for _, d := range []image.Digest{art.layer, art.config, art.manifest} {
		if err := os.WriteFile(blobPath(dir, d), []byte("poison"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := pull(t, open(t, dir, mib), art.app)
	if !bytes.Equal(got, module(t, "hello")) {
		t.Fatal("the corrupted module was returned")
	}
	if n := r.blobRequests(art.layer); n != 2 {
		t.Fatalf("layer requested %d times, want 2", n)
	}
}

// A blob changed after it was verified in this process must still not be run.
func TestBlobChangedUnderTheCacheIsRefused(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	dir := t.TempDir()
	c := open(t, dir, mib)
	pull(t, c, art.app)
	if err := os.WriteFile(blobPath(dir, art.layer), module(t, "exit3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Pull(context.Background(), c, art.app); !errors.Is(err, image.ErrDigest) {
		t.Fatalf("got %v, want a digest error", err)
	}
}

func TestLyingRegistryIsRefused(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	r.blobs[string(art.layer)] = module(t, "exit3")
	dir := t.TempDir()
	if _, err := Pull(context.Background(), open(t, dir, mib), art.app); err == nil {
		t.Fatal("a blob with another digest was accepted")
	}
	if _, err := os.Lstat(blobPath(dir, art.layer)); !os.IsNotExist(err) {
		t.Fatalf("the refused blob is in the cache: %v", err)
	}
}

func TestMirrors(t *testing.T) {
	r, lying, good, down := newRegistry(t), newRegistry(t), newRegistry(t), newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	lying.push(module(t, "hello"), image.MediaTypeWasmLayer)
	lying.blobs[string(art.layer)] = module(t, "exit3")
	good.push(module(t, "hello"), image.MediaTypeWasmLayer)
	down.Close()

	a := art.app
	a.Mirrors = []string{down.URL, lying.URL}
	pull(t, open(t, t.TempDir(), mib), a)
	if lying.blobRequests(art.layer) != 1 || r.blobRequests(art.layer) != 1 {
		t.Fatalf("lying mirror %d, registry %d", lying.blobRequests(art.layer), r.blobRequests(art.layer))
	}

	before := r.requests()
	a.Mirrors = []string{good.URL}
	pull(t, open(t, t.TempDir(), mib), a)
	if r.requests() != before {
		t.Fatal("the registry was asked although the mirror had everything")
	}
}

func TestOnlyOneWasmLayerRuns(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeOCILayer)
	_, err := Pull(context.Background(), open(t, t.TempDir(), mib), art.app)
	if err == nil || !strings.Contains(err.Error(), "not a wasm artifact") {
		t.Fatalf("got %v", err)
	}
}

func TestLayerOverTheBound(t *testing.T) {
	r := newRegistry(t)
	art := r.push(make([]byte, 2*mib), image.MediaTypeWasmLayer)
	_, err := Pull(context.Background(), open(t, t.TempDir(), mib), art.app)
	if !errors.Is(err, image.ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
	if r.blobRequests(art.layer) != 0 {
		t.Fatal("the oversized layer was requested")
	}
}

// blob is a distinct layer of n bytes.
func blob(seed byte, n int) []byte { return bytes.Repeat([]byte{seed}, n) }

// boot is one first boot with one configured image.
func boot(t *testing.T, dir string, art artifact) error {
	t.Helper()
	c, err := OpenCache(dir, mib, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Configure([]string{art.manifest.Encoded()}); err != nil {
		t.Fatal(err)
	}
	_, err = Pull(context.Background(), c, art.app)
	return err
}

func TestQuotaEvictionKeepsCurrentAndPrevious(t *testing.T) {
	r := newRegistry(t)
	const size = 400 << 10 // two fit in 1 MiB, three do not
	a := r.push(blob('a', size), image.MediaTypeWasmLayer)
	b := r.push(blob('b', size), image.MediaTypeWasmLayer)
	c := r.push(blob('c', size), image.MediaTypeWasmLayer)
	dir := t.TempDir()
	for _, art := range []artifact{a, b, c} {
		if err := boot(t, dir, art); err != nil {
			t.Fatal(err)
		}
	}
	has := func(art artifact) bool {
		_, err := os.Lstat(blobPath(dir, art.layer))
		return err == nil
	}
	if has(a) || !has(b) || !has(c) {
		t.Fatalf("a=%v b=%v c=%v, want only the current and previous images", has(a), has(b), has(c))
	}
	// A repeated boot with the same document keeps the previous image.
	if err := boot(t, dir, c); err != nil {
		t.Fatal(err)
	}
	// b is still the previous one: what no image needs goes before it, though
	// it was used later.
	for _, junk := range []byte{'x', 'y'} {
		kache := open(t, dir, mib)
		if err := kache.Configure([]string{c.manifest.Encoded()}); err != nil {
			t.Fatal(err)
		}
		if _, err := put(kache, string(blob(junk, 150<<10))); err != nil {
			t.Fatal(err)
		}
		kache.Close()
	}
	if !has(b) || !has(c) {
		t.Fatalf("b=%v c=%v, want the previous and current images", has(b), has(c))
	}
	// An image that does not fit beside the previous one displaces it: what is
	// configured is never kept out.
	d := r.push(blob('d', 700<<10), image.MediaTypeWasmLayer)
	if err := boot(t, dir, d); err != nil {
		t.Fatal(err)
	}
	if has(b) || has(c) || !has(d) {
		t.Fatalf("b=%v c=%v d=%v, want the configured image alone", has(b), has(c), has(d))
	}
}

func TestCacheBackend(t *testing.T) {
	dir := t.TempDir()
	c := open(t, dir, mib)
	d := image.FromBytes([]byte("x"))
	for _, bad := range []string{"", "../pins.json", strings.Repeat("g", 64), strings.Repeat("A", 64), strings.Repeat("a", 63)} {
		if c.HasBlob(bad) || c.PutBlob(bad, strings.NewReader("x")) == nil || c.DeleteBlob(bad) == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if _, err := c.OpenBlob(d.Encoded()); !errors.Is(err, image.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if err := c.PutBlob(d.Encoded(), io.MultiReader(strings.NewReader("x"), failing{})); err == nil || c.HasBlob(d.Encoded()) {
		t.Fatalf("a failed write left a blob (%v)", err)
	}
	if err := c.PutBlob(d.Encoded(), bytes.NewReader(blob(0, int(mib)+1))); !errors.Is(err, ErrQuota) || c.HasBlob(d.Encoded()) {
		t.Fatalf("got %v", err)
	}
	for range 2 { // the second write replaces the first
		if err := c.PutBlob(d.Encoded(), strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	if c.used != 1 {
		t.Fatalf("used %d, want 1", c.used)
	}
	if l, err := c.ListBlobs(); err != nil || len(l) != 1 || l[0] != d.Encoded() {
		t.Fatalf("list %v %v", l, err)
	}
	if err := c.DeleteBlob(d.Encoded()); err != nil || c.HasBlob(d.Encoded()) || c.used != 0 {
		t.Fatalf("delete: %v, used %d", err, c.used)
	}
	if es, err := os.ReadDir(filepath.Join(dir, "tmp")); err != nil || len(es) != 0 {
		t.Fatalf("tmp: %v %v", es, err)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("cut") }

func TestReopenedCacheCountsCleansAndSurvivesBadPins(t *testing.T) {
	dir := t.TempDir()
	d := image.FromBytes([]byte("abc"))
	c := open(t, dir, mib)
	if err := c.PutBlob(d.Encoded(), strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		filepath.Join("tmp", "left"):              []byte("half"),
		"pins.json":                               []byte("{"),
		filepath.Join("blobs", "sha256", "other"): []byte("not a blob"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logged []string
	c2, err := OpenCache(dir, mib, func(f string, _ ...any) { logged = append(logged, f) })
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if c2.used != 3 {
		t.Fatalf("used %d, want 3", c2.used)
	}
	if len(logged) != 1 {
		t.Fatalf("logged %v, want the pin file", logged)
	}
	if _, err := os.Lstat(filepath.Join(dir, "tmp", "left")); !os.IsNotExist(err) {
		t.Fatalf("tmp not cleaned: %v", err)
	}
}

func TestCacheDirRefused(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCache(file, mib, t.Logf); err == nil {
		t.Error("a file accepted as the cache")
	}
	m := &Manager{Logf: t.Logf}
	if err := m.RunApps(context.Background(), &config.Config{Apps: []config.App{{}}, CacheDir: file, CacheMaxBytes: mib}); err == nil {
		t.Error("RunApps ran without a cache")
	}
	if err := m.RunApps(context.Background(), &config.Config{}); err != nil {
		t.Errorf("no app: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // no owner, mode or unprivileged symlink to judge
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCache(link, mib, t.Logf); err == nil {
		t.Error("a symbolic link accepted as the cache")
	}
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCache(open, mib, t.Logf); err == nil {
		t.Error("a world-writable cache accepted")
	}
	inner := seeded(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(inner, "tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCache(inner, mib, t.Logf); err == nil {
		t.Error("a linked tmp accepted")
	}
}

func auths(host, userpass string) string {
	return `{"auths":{"` + host + `":{"auth":"` + base64.StdEncoding.EncodeToString([]byte(userpass)) + `"}}}`
}

func secret(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCredentials(t *testing.T) {
	for _, bearer := range []bool{false, true} {
		r := newRegistry(t)
		art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
		r.basic, r.bearer = "u:p4ss", bearer
		a := art.app
		if _, err := Pull(context.Background(), open(t, t.TempDir(), mib), a); err == nil {
			t.Fatalf("bearer=%v: pulled without credentials", bearer)
		}
		a.CredentialsFile = secret(t, auths(r.host(), r.basic))
		pull(t, open(t, t.TempDir(), mib), a)
	}
}

// A redirect to another host must not carry the credentials.
func TestCredentialsStayOnTheirHost(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if h := req.Header.Get("Authorization"); h != "" {
			leaked = append(leaked, h)
		}
		p := strings.Split(req.URL.Path, "/")
		r.mu.Lock()
		defer r.mu.Unlock()
		_, _ = w.Write(r.blobs[p[len(p)-1]])
	}))
	defer other.Close()
	r.basic, r.elsewhere = "u:p4ss", other.URL
	art.app.CredentialsFile = secret(t, auths(r.host(), r.basic))
	pull(t, open(t, t.TempDir(), mib), art.app)
	if len(leaked) != 0 {
		t.Fatalf("credentials sent to another host: %d times", len(leaked))
	}
}

type recorder struct{ got string }

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req.Header.Get("Authorization")
	return &http.Response{}, nil
}

func TestBasicAuthOnlyOverTLSOrLoopback(t *testing.T) {
	rec := &recorder{}
	rt := basicAuth{rec, map[string]string{"reg.example": "abc", "localhost:5000": "def"}}
	for _, c := range []struct{ url, header, want string }{
		{"https://reg.example/v2/", "", "Basic abc"},
		{"http://reg.example/v2/", "", ""},
		{"http://localhost:5000/v2/", "", "Basic def"},
		{"https://other.example/v2/", "", ""},
		{"https://reg.example/v2/", "Bearer t", "Bearer t"},
	} {
		req, err := http.NewRequest(http.MethodGet, c.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		if _, err := rt.RoundTrip(req); err != nil || rec.got != c.want {
			t.Errorf("%s: sent %q, want %q (%v)", c.url, rec.got, c.want, err)
		}
	}
}

func TestCredentialsFileRefused(t *testing.T) {
	good := secret(t, auths("reg.example", "u:p"))
	if m, err := loadCredentials(good); err != nil || len(m) != 1 {
		t.Fatalf("%v %v", m, err)
	}
	notBase64 := `{"auths":{"reg.example":{"auth":"s3cret!"}}}`
	for name, p := range map[string]string{
		"missing":    filepath.Join(t.TempDir(), "none"),
		"directory":  t.TempDir(),
		"not JSON":   secret(t, "s3cret"),
		"not base64": secret(t, notBase64),
		"no colon":   secret(t, auths("reg.example", "s3cret")),
		"too large":  secret(t, auths("reg.example", "u:"+strings.Repeat("s", maxCredentials))),
	} {
		_, err := loadCredentials(p)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "c3NzcHJl") {
			t.Errorf("%s: the error repeats the file: %v", name, err)
		}
	}
	a := config.App{Image: "reg.example/a@sha256:" + strings.Repeat("0", 64), CredentialsFile: "/nonexistent"}
	if _, err := Pull(context.Background(), open(t, t.TempDir(), mib), a); err == nil || !strings.Contains(err.Error(), "credentials_file") {
		t.Errorf("pull: %v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCredentials(link); err == nil {
		t.Error("a symbolic link accepted")
	}
	if err := os.Chmod(good, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCredentials(good); err == nil {
		t.Error("a world-readable file accepted")
	}
}

func TestRun(t *testing.T) {
	a := config.App{Name: "t"}
	if err := Run(context.Background(), a, module(t, "exit3"), io.Discard); err == nil || !strings.Contains(err.Error(), "exit_code(3)") {
		t.Errorf("exit 3: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := Run(ctx, a, module(t, "spin"), io.Discard); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("spin: %v", err)
	}
	if err := Run(context.Background(), a, []byte("not wasm"), io.Discard); err == nil {
		t.Error("garbage ran")
	}
}

func TestAFailedAppDoesNotStopTheNext(t *testing.T) {
	r := newRegistry(t)
	bad, good := r.push(module(t, "exit3"), image.MediaTypeWasmLayer), r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	bad.app.Name = "bad"
	gone := good.app
	gone.Name, gone.Image = "gone", r.host()+"/demo/app@sha256:"+strings.Repeat("0", 64)
	var out bytes.Buffer
	m := &Manager{Logf: t.Logf, Timeout: time.Minute, Output: func(_ string, fn func(io.Writer) error) error { return fn(&out) }}
	err := m.RunApps(context.Background(), &config.Config{
		Apps: []config.App{bad.app, gone, good.app}, CacheDir: t.TempDir(), CacheMaxBytes: mib,
	})
	if err == nil || !strings.Contains(err.Error(), `app "bad"`) || !strings.Contains(err.Error(), `app "gone": pull`) {
		t.Fatalf("got %v", err)
	}
	if !strings.HasPrefix(out.String(), "hello\n") {
		t.Fatalf("the last app did not run: %q", out.String())
	}
}

func TestTimeoutBoundsOneApp(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "spin"), image.MediaTypeWasmLayer)
	m := &Manager{Logf: t.Logf, Timeout: time.Second, Output: func(_ string, fn func(io.Writer) error) error { return fn(io.Discard) }}
	err := m.RunApps(context.Background(), &config.Config{Apps: []config.App{art.app}, CacheDir: t.TempDir(), CacheMaxBytes: mib})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestCappedOutput(t *testing.T) {
	var b bytes.Buffer
	c := &capped{w: &b, left: 3}
	for _, s := range []string{"ab", "cd", "ef"} {
		if n, err := c.Write([]byte(s)); n != 2 || err != nil {
			t.Fatal(n, err)
		}
	}
	if b.String() != "abc" {
		t.Fatalf("got %q", b.String())
	}
}

// BenchmarkColdPull pulls into an empty cache from an in-process registry.
func BenchmarkColdPull(b *testing.B) {
	r := newRegistry(b)
	art := r.push(module(b, "hello"), image.MediaTypeWasmLayer)
	for b.Loop() {
		dir := b.TempDir()
		c, err := OpenCache(dir, mib, b.Logf)
		if err != nil {
			b.Fatal(err)
		}
		pull(b, c, art.app)
		c.Close()
	}
}

// BenchmarkWarmStart opens a filled cache, reads the module and runs it.
func BenchmarkWarmStart(b *testing.B) {
	r := newRegistry(b)
	art := r.push(module(b, "hello"), image.MediaTypeWasmLayer)
	dir := b.TempDir()
	m := &Manager{Logf: func(string, ...any) {}, Output: func(_ string, fn func(io.Writer) error) error { return fn(io.Discard) }}
	cfg := &config.Config{Apps: []config.App{art.app}, CacheDir: dir, CacheMaxBytes: mib}
	if err := m.RunApps(context.Background(), cfg); err != nil {
		b.Fatal(err)
	}
	r.Close()
	for b.Loop() {
		if err := m.RunApps(context.Background(), cfg); err != nil {
			b.Fatal(err)
		}
	}
}
