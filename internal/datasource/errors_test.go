package datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloud-boot/guest-init/internal/confine"
	fat32 "github.com/go-filesystems/fat32"
	filesystem "github.com/go-filesystems/interface"
)

func mustContain(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}

// fakeFS is a filesystem.Filesystem whose three read operations are scripted.
type fakeFS struct {
	filesystem.Filesystem
	stat func(string) (filesystem.Stat, error)
	list func(string) ([]filesystem.DirEntry, error)
	read func(string) ([]byte, error)
}

func (f fakeFS) Stat(p string) (filesystem.Stat, error)          { return f.stat(p) }
func (f fakeFS) ListDir(p string) ([]filesystem.DirEntry, error) { return f.list(p) }
func (f fakeFS) ReadFile(p string) ([]byte, error)               { return f.read(p) }

func entries(names ...string) []filesystem.DirEntry {
	var out []filesystem.DirEntry
	for i, n := range names {
		out = append(out, filesystem.NewDirEntry(uint64(i+1), n, 0))
	}
	return out
}

func sized(n uint64) func(string) (filesystem.Stat, error) {
	return func(string) (filesystem.Stat, error) { return filesystem.NewStat(0, n, 1), nil }
}

func TestFsTreeVersionsErrors(t *testing.T) {
	statErr, listErr := errors.New("stat failed"), errors.New("list failed")
	// Stat fails and the case-insensitive lookup fails too: the STAT error
	// is the one reported.
	tr := fsTree{fakeFS{
		stat: func(string) (filesystem.Stat, error) { return nil, statErr },
		list: func(string) ([]filesystem.DirEntry, error) { return nil, listErr },
	}}
	_, err := tr.Versions(context.Background())
	if !errors.Is(err, statErr) || errors.Is(err, listErr) {
		t.Fatalf("error = %v, want the Stat error", err)
	}
	// Stat succeeds, listing fails: the listing error surfaces.
	tr = fsTree{fakeFS{
		stat: sized(0),
		list: func(string) ([]filesystem.DirEntry, error) { return nil, listErr },
	}}
	if _, err = tr.Versions(context.Background()); !errors.Is(err, listErr) {
		t.Fatalf("error = %v, want the ListDir error", err)
	}
	// Stat reports not-exist for the exact name: resolved case-insensitively.
	tr = fsTree{fakeFS{
		stat: func(string) (filesystem.Stat, error) { return nil, fs.ErrNotExist },
		list: func(p string) ([]filesystem.DirEntry, error) {
			if p == "/" {
				return entries("OPENSTACK"), nil
			}
			if p == "/OPENSTACK" {
				return entries("2018-08-27;1", "LATEST;1"), nil
			}
			return nil, fmt.Errorf("unexpected dir %q", p)
		},
	}}
	got, err := tr.Versions(context.Background())
	if err != nil || len(got) != 2 || got[0] != "2018-08-27" || got[1] != "latest" {
		t.Fatalf("versions = %v, %v", got, err)
	}
}

func TestFsTreeResolveListError(t *testing.T) {
	listErr := errors.New("list failed")
	tr := fsTree{fakeFS{list: func(string) ([]filesystem.DirEntry, error) { return nil, listErr }}}
	_, err := tr.resolve("/openstack/latest")
	if !errors.Is(err, listErr) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want the ListDir error", err)
	}
}

func TestFsTreeGetSizeCap(t *testing.T) {
	read := 0
	body := []byte("0123456789a") // 11 bytes
	tr := fsTree{fakeFS{
		stat: sized(11),
		read: func(string) ([]byte, error) { read++; return body, nil },
	}}
	_, err := tr.Get(context.Background(), "latest", "f", 10)
	if !errors.Is(err, confine.ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
	if read != 0 {
		t.Error("the file was read although its declared size exceeds the cap")
	}
	got, err := tr.Get(context.Background(), "latest", "f", 11)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("size == cap refused: %v", err)
	}
}

func TestFsTreeGetReadErrors(t *testing.T) {
	// ReadFile says not-exist: that is ErrNotFound, not the raw error.
	tr := fsTree{fakeFS{
		stat: sized(1),
		read: func(string) ([]byte, error) { return nil, fmt.Errorf("gone: %w", fs.ErrNotExist) },
	}}
	if _, err := tr.Get(context.Background(), "latest", "f", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
	// The declared size lies: the bytes read are checked against the cap too.
	tr = fsTree{fakeFS{
		stat: sized(1),
		read: func(string) ([]byte, error) { return bytes.Repeat([]byte("a"), 11), nil },
	}}
	if _, err := tr.Get(context.Background(), "latest", "f", 10); !errors.Is(err, confine.ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
	tr = fsTree{fakeFS{
		stat: sized(1),
		read: func(string) ([]byte, error) { return bytes.Repeat([]byte("a"), 10), nil },
	}}
	if b, err := tr.Get(context.Background(), "latest", "f", 10); err != nil || len(b) != 10 {
		t.Fatalf("len == cap refused: %v", err)
	}
	other := errors.New("io error")
	tr = fsTree{fakeFS{
		stat: sized(1),
		read: func(string) ([]byte, error) { return nil, other },
	}}
	if _, err := tr.Get(context.Background(), "latest", "f", 10); !errors.Is(err, other) || errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want the read error", err)
	}
}

func TestConfigDriveDirErrors(t *testing.T) {
	_, err := (&ConfigDrive{Dir: filepath.Join(t.TempDir(), "absent")}).Fetch(context.Background())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing Dir: error = %v", err)
	}
	mustContain(t, err, "config-drive:")
	// A Dir without openstack/: the ReadDir error, not "no supported version".
	_, err = (&ConfigDrive{Dir: t.TempDir()}).Fetch(context.Background())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no openstack dir: error = %v, want ErrNotExist", err)
	}
	mustContain(t, err, "listing versions")
}

func TestConfigDriveAbsentDeviceIsNotAnError(t *testing.T) {
	_, err := (&ConfigDrive{Devices: []string{filepath.Join(t.TempDir(), "absent")}}).Fetch(context.Background())
	mustContain(t, err, "no device labelled")
}

func TestOpenImageSizeGuard(t *testing.T) {
	img, err := os.ReadFile("testdata/config-2-joliet.iso")
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{0, -1} {
		_, err := OpenImage(context.Background(), "iso", bytes.NewReader(img), size)
		if !errors.Is(err, errNoDrive) {
			t.Errorf("size %d: error = %v, want errNoDrive", size, err)
		}
	}
}

func TestConfigDriveFATWrongLabel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "other.img")
	f, err := fat32.Format(path, 64<<20, fat32.FormatConfig{Label: "OTHER"})
	if err != nil {
		t.Skipf("fat32.Format: %v", err)
	}
	for _, d := range []string{"/openstack", "/openstack/latest"} {
		if err := f.MkDir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.WriteFile("/openstack/latest/meta_data.json", []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	img, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = OpenImage(context.Background(), "fat", bytes.NewReader(img), int64(len(img)))
	if !errors.Is(err, errNoDrive) {
		t.Fatalf("error = %v, want errNoDrive: a volume labelled OTHER must not be read", err)
	}
}

// fakeTransport scripts load().
type fakeTransport struct {
	versions []string
	verr     error
	get      func(v, file string) ([]byte, error)
}

func (f fakeTransport) Versions(context.Context) ([]string, error) { return f.versions, f.verr }
func (f fakeTransport) Get(_ context.Context, v, file string, _ int64) ([]byte, error) {
	return f.get(v, file)
}

func TestLoadErrors(t *testing.T) {
	cause := errors.New("listing broke")
	_, err := load(context.Background(), "x", fakeTransport{verr: cause})
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want the Versions error", err)
	}
	mustContain(t, err, "listing versions")

	_, err = load(context.Background(), "x", fakeTransport{versions: []string{"2001-01-01", "bogus"}})
	mustContain(t, err, "no supported version")

	_, err = load(context.Background(), "x", fakeTransport{
		versions: []string{"2018-08-27"},
		get:      func(string, string) ([]byte, error) { return []byte("{"), nil },
	})
	mustContain(t, err, "version 2018-08-27")
	var se *json.SyntaxError
	if !errors.As(err, &se) {
		t.Errorf("error = %v, want a JSON syntax error", err)
	}
}

func TestParseMetaSyntaxError(t *testing.T) {
	_, err := ParseMeta([]byte("{"))
	var se *json.SyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want a JSON syntax error, not the uuid refusal", err)
	}
	mustContain(t, err, "meta_data.json:")
}

func TestBaseURLRefusals(t *testing.T) {
	for _, u := range []string{"file:///etc", "ftp://x", "http://", "http://[::1", "x"} {
		_, err := fast(u).Fetch(context.Background())
		mustContain(t, err, "bad base URL")
	}
	m := &MetadataService{}
	if b, err := m.base(); err != nil || b != DefaultMetadataURL {
		t.Errorf("default base = %q, %v", b, err)
	}
	for in, want := range map[string]string{
		"https://example.com/":   "https://example.com",
		"http://10.0.0.1:8080//": "http://10.0.0.1:8080",
	} {
		if b, err := (&MetadataService{BaseURL: in}).base(); err != nil || b != want {
			t.Errorf("base(%q) = %q, %v; want %q", in, b, err, want)
		}
	}
}

// countRT counts the requests that go through a custom client.
type countRT struct {
	n    atomic.Int32
	next http.RoundTripper
}

func (c *countRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.next.RoundTrip(r)
}

func TestCustomClientIsUsed(t *testing.T) {
	s := service(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "#!/bin/sh\n") })
	rt := &countRT{next: http.DefaultTransport}
	m := fast(s.URL)
	m.Client = &http.Client{Transport: rt}
	if _, err := m.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rt.n.Load() == 0 {
		t.Error("the configured Client was ignored")
	}
}

func TestVersionsGetError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer s.Close()
	_, err := fast(s.URL).Fetch(context.Background())
	mustContain(t, err, "listing versions")
	mustContain(t, err, "403")
}

// sleepCounter returns a sleep stub counting its calls.
func sleepCounter(n *atomic.Int32, err error) func(context.Context, time.Duration) error {
	return func(context.Context, time.Duration) error { n.Add(1); return err }
}

func TestNoRetryForFinalErrors(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter, r *http.Request){
		"404":       func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) },
		"403":       func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", 403) },
		"499":       func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", 499) },
		"oversized": func(w http.ResponseWriter, _ *http.Request) { w.Write(bytes.Repeat([]byte("a"), MaxUserData+1)) },
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			var hits, sleeps atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/openstack", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "2018-08-27\n") })
			mux.HandleFunc("/openstack/2018-08-27/meta_data.json", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, meta) })
			mux.HandleFunc("/openstack/2018-08-27/user_data", func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				h(w, r)
			})
			s := httptest.NewServer(mux)
			defer s.Close()
			m := fast(s.URL)
			m.sleep = sleepCounter(&sleeps, nil)
			m.Fetch(context.Background())
			if hits.Load() != 1 || sleeps.Load() != 0 {
				t.Errorf("hits=%d sleeps=%d, want a single attempt", hits.Load(), sleeps.Load())
			}
		})
	}
}

func TestNoRetryAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sleeps atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		http.Error(w, "boom", 500)
	}))
	defer s.Close()
	m := fast(s.URL)
	m.sleep = sleepCounter(&sleeps, nil)
	if _, err := m.Fetch(ctx); err == nil {
		t.Fatal("no error")
	}
	if sleeps.Load() != 0 {
		t.Errorf("retried %d times after the context was cancelled", sleeps.Load())
	}
}

func TestSleepErrorAborts(t *testing.T) {
	var hits, sleeps atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", 500)
	}))
	defer s.Close()
	boom := errors.New("sleep interrupted")
	m := fast(s.URL)
	m.sleep = sleepCounter(&sleeps, boom)
	_, err := m.Fetch(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the sleep error", err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1: the backoff failed, no further request", hits.Load())
	}
}

func TestOnceErrors(t *testing.T) {
	m := fast("http://127.0.0.1:1")
	tr := &httpTransport{m: m, base: m.BaseURL}
	_, err := tr.once(context.Background(), "http://a\x7fb/x", 10)
	mustContain(t, err, "invalid control character")

	// A connection that is refused.
	s := httptest.NewServer(http.NotFoundHandler())
	url := s.URL
	s.Close()
	_, err = tr.once(context.Background(), url+"/x", 10)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("closed server: error = %v", err)
	}

	// A body cut short of its Content-Length.
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		io.WriteString(w, "short")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer s.Close()
	_, err = tr.once(context.Background(), s.URL+"/x", 1000)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated body: error = %v, want ErrUnexpectedEOF", err)
	}
}

func TestFetchGivesUpOnConnectionRefused(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	url := s.URL
	s.Close()
	_, err := fast(url).Fetch(context.Background())
	mustContain(t, err, "after 4 attempts")
}
