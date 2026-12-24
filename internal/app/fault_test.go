package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-wasmcontainers/engine/image"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/sys"

	"github.com/cloud-boot/guest-init/internal/config"
)

var errInjected = errors.New("injected")

// set replaces *p for the duration of the test.
func set[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// faults says which calls fail, by "operation name", or "operation dir/*".
// Unless said otherwise the call is still made and its results are returned
// beside the error: what comes with an error must not be used, and a caller
// that does is caught.
type faults map[string]bool

func (f faults) err(op, name string) error {
	if f[op+" "+name] || f[op+" "+path.Dir(name)+"/*"] {
		return errInjected
	}
	return nil
}

func keep(err, injected error) error {
	if injected != nil {
		return injected
	}
	return err
}

type faultRoot struct {
	dirFS
	f faults
}

func (r faultRoot) Stat(n string) (os.FileInfo, error) {
	fi, err := r.dirFS.Stat(n)
	return fi, keep(err, r.f.err("stat", n))
}

func (r faultRoot) Lstat(n string) (os.FileInfo, error) {
	fi, err := r.dirFS.Lstat(n)
	return fi, keep(err, r.f.err("lstat", n))
}

func (r faultRoot) MkdirAll(n string, m fs.FileMode) error {
	return keep(r.dirFS.MkdirAll(n, m), r.f.err("mkdir", n))
}

func (r faultRoot) FS() fs.FS { return faultDir{r.dirFS.FS(), r.f} }

func (r faultRoot) Open(n string) (file, error) {
	x, err := r.dirFS.Open(n)
	return faultFile{x, r.f, n}, keep(err, r.f.err("open", n))
}

func (r faultRoot) OpenFile(n string, flag int, m fs.FileMode) (file, error) {
	x, err := r.dirFS.OpenFile(n, flag, m)
	return faultFile{x, r.f, n}, keep(err, r.f.err("create", n))
}

// Rename does not happen when it fails.
func (r faultRoot) Rename(o, n string) error {
	if err := r.f.err("rename", n); err != nil {
		return err
	}
	return r.dirFS.Rename(o, n)
}

func (r faultRoot) WriteFile(n string, b []byte, m fs.FileMode) error {
	return keep(r.dirFS.WriteFile(n, b, m), r.f.err("write", n))
}

// Chtimes marks the use of a blob: "then op name" makes "op name" fail from then
// on.
func (r faultRoot) Chtimes(n string, atime, mtime time.Time) error {
	for _, op := range []string{"open", "read"} {
		if r.f["then "+op+" "+n] {
			r.f[op+" "+n] = true
		}
	}
	return r.dirFS.Chtimes(n, atime, mtime)
}

type faultDir struct {
	fs.FS
	f faults
}

func (d faultDir) ReadDir(n string) ([]fs.DirEntry, error) {
	es, err := fs.ReadDir(d.FS, n)
	return es, keep(err, d.f.err("readdir", n))
}

// faultFile fails "read" at the end of the content, after all of it was
// delivered, and "sync" and "close" after doing them.
type faultFile struct {
	file
	f    faults
	name string
}

func (x faultFile) Read(p []byte) (int, error) {
	n, err := x.file.Read(p)
	if err == io.EOF {
		err = keep(err, x.f.err("read", x.name))
	}
	return n, err
}

func (x faultFile) Sync() error  { return keep(x.file.Sync(), x.f.err("sync", x.name)) }
func (x faultFile) Close() error { return keep(x.file.Close(), x.f.err("close", x.name)) }

// faulty makes every cache opened from now on fail as the result says. It may
// be filled later.
func faulty(t *testing.T) faults {
	t.Helper()
	f := faults{}
	real := openRoot
	set(t, &openRoot, func(dir string) (dirFS, error) {
		r, err := real(dir)
		return faultRoot{r, f}, err
	})
	return f
}

func put(c *Cache, s string) (image.Digest, error) {
	d := image.FromBytes([]byte(s))
	return d, c.PutBlob(d.Encoded(), strings.NewReader(s))
}

func TestOpenCacheReportsEveryFailure(t *testing.T) {
	for _, op := range []string{
		"stat .",
		"mkdir " + blobDir, "mkdir " + tmpDir,
		"lstat " + blobDir, "lstat " + tmpDir,
		"readdir " + tmpDir, "readdir " + blobDir,
		"lstat " + markerFile, "readdir .", "write " + markerFile,
	} {
		t.Run(op, func(t *testing.T) {
			faulty(t)[op] = true
			if _, err := OpenCache(t.TempDir(), mib, t.Logf); !errors.Is(err, errInjected) {
				t.Fatalf("got %v", err)
			}
		})
	}
	t.Run("lstat", func(t *testing.T) {
		set(t, &lstat, func(p string) (os.FileInfo, error) {
			fi, _ := os.Lstat(p)
			return fi, errInjected
		})
		if _, err := OpenCache(t.TempDir(), mib, t.Logf); !errors.Is(err, errInjected) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("open root", func(t *testing.T) {
		real := openRoot
		set(t, &openRoot, func(dir string) (dirFS, error) {
			r, _ := real(dir)
			// Nothing else closes it, and Windows cannot remove an open directory.
			t.Cleanup(func() { r.Close() })
			return r, errInjected
		})
		if _, err := OpenCache(t.TempDir(), mib, t.Logf); !errors.Is(err, errInjected) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("mkdir of the cache itself", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var pe *fs.PathError
		if _, err := OpenCache(file, mib, t.Logf); !errors.As(err, &pe) || pe.Op != "mkdir" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("swapped directory", func(t *testing.T) {
		other := t.TempDir()
		set(t, &lstat, func(string) (os.FileInfo, error) { return os.Lstat(other) })
		if _, err := OpenCache(t.TempDir(), mib, t.Logf); err == nil || !strings.Contains(err.Error(), "changed while") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestNewCacheLogsNothing(t *testing.T) {
	c, err := OpenCache(t.TempDir(), mib, func(f string, a ...any) { t.Errorf("logged "+f, a...) })
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestPutBlobReportsEveryFailure(t *testing.T) {
	d := image.FromBytes([]byte("x"))
	for _, op := range []string{
		"create " + tmpDir + "/*", "sync " + tmpDir + "/*", "close " + tmpDir + "/*",
		"rename " + blobDir + "/" + d.Encoded(),
	} {
		t.Run(op, func(t *testing.T) {
			f := faulty(t)
			c := open(t, t.TempDir(), mib)
			f[op] = true
			if _, err := put(c, "x"); !errors.Is(err, errInjected) {
				t.Fatalf("got %v", err)
			}
			if c.used != 0 || c.HasBlob(d.Encoded()) {
				t.Fatalf("a failed write left a blob, used %d", c.used)
			}
		})
	}
}

// A blob that could not be read to its end is not verified, even when what was
// read has the right digest.
func TestBlobWithAReadErrorIsNotVerified(t *testing.T) {
	for _, op := range []string{"open", "read"} {
		t.Run(op, func(t *testing.T) {
			f := faulty(t)
			dir := t.TempDir()
			d, err := put(open(t, dir, mib), "x")
			if err != nil {
				t.Fatal(err)
			}
			c := open(t, dir, mib)
			f[op+" "+blobDir+"/"+d.Encoded()] = true
			if c.HasBlob(d.Encoded()) {
				t.Fatal("accepted")
			}
		})
	}
}

// A blob larger than the whole quota is refused before anything is removed for
// it.
func TestOversizedBlobEvictsNothing(t *testing.T) {
	dir := t.TempDir()
	small, err := put(open(t, dir, mib), "small")
	if err != nil {
		t.Fatal(err)
	}
	c := open(t, dir, mib)
	big := strings.Repeat("b", int(mib)+1)
	err = c.PutBlob(image.FromBytes([]byte(big)).Encoded(), strings.NewReader(big))
	if !errors.Is(err, ErrQuota) || !strings.Contains(err.Error(), "is larger than") {
		t.Fatalf("got %v", err)
	}
	if !c.HasBlob(small.Encoded()) {
		t.Fatal("a blob was evicted for one that can never fit")
	}
}

func TestEvictionListsOnlyWhenOverQuota(t *testing.T) {
	f := faulty(t)
	c := open(t, t.TempDir(), 4)
	f["readdir "+blobDir] = true
	if _, err := put(c, "abc"); err != nil {
		t.Fatalf("a blob that fits: %v", err)
	}
	if _, err := put(c, "de"); !errors.Is(err, errInjected) {
		t.Fatalf("over the quota: %v", err)
	}
	if _, err := c.ListBlobs(); !errors.Is(err, errInjected) {
		t.Fatalf("list: %v", err)
	}
}

func TestSavePinsReportsEveryFailure(t *testing.T) {
	t.Run("marshal", func(t *testing.T) {
		c := open(t, t.TempDir(), mib)
		set(t, &marshalPins, func(v any) ([]byte, error) {
			b, _ := json.Marshal(v)
			return b, errInjected
		})
		if err := c.Configure(nil); !errors.Is(err, errInjected) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("write", func(t *testing.T) {
		f := faulty(t)
		c := open(t, t.TempDir(), mib)
		f["write "+tmpDir+"/"+pinsFile] = true
		if err := c.Configure(nil); !errors.Is(err, errInjected) {
			t.Fatalf("got %v", err)
		}
	})
}

// recording is a manager that counts the runs.
func recording(t *testing.T) (*Manager, *int) {
	n := new(int)
	return &Manager{Logf: t.Logf, Output: func(_ string, fn func(io.Writer) error) error {
		*n++
		return fn(io.Discard)
	}}, n
}

func TestRunAppsStopsBeforeAnyApp(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	t.Run("bad image", func(t *testing.T) {
		m, runs := recording(t)
		bad := config.App{Name: "bad", Image: "no digest"}
		_, want := config.ParseImage(bad.Image)
		err := m.RunApps(context.Background(), &config.Config{Apps: []config.App{art.app, bad}, CacheDir: t.TempDir(), CacheMaxBytes: mib})
		if want == nil || err == nil || err.Error() != `app "bad": `+want.Error() || *runs != 0 {
			t.Fatalf("got %v after %d runs", err, *runs)
		}
	})
	t.Run("pins not saved", func(t *testing.T) {
		faulty(t)["write "+tmpDir+"/"+pinsFile] = true
		m, runs := recording(t)
		err := m.RunApps(context.Background(), &config.Config{Apps: []config.App{art.app}, CacheDir: t.TempDir(), CacheMaxBytes: mib})
		if !errors.Is(err, errInjected) || !strings.HasPrefix(err.Error(), "cache: ") || *runs != 0 {
			t.Fatalf("got %v after %d runs", err, *runs)
		}
	})
}

func TestPullReportsEveryFailure(t *testing.T) {
	r := newRegistry(t)
	art := r.push(module(t, "hello"), image.MediaTypeWasmLayer)
	t.Run("bad image", func(t *testing.T) {
		_, want := config.ParseImage("no digest")
		_, err := Pull(context.Background(), open(t, t.TempDir(), mib), config.App{Image: "no digest"})
		if want == nil || err == nil || err.Error() != want.Error() {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("store", func(t *testing.T) {
		real := newStore
		set(t, &newStore, func(b image.Backend) (*image.Store, error) {
			s, _ := real(b)
			return s, errInjected
		})
		if _, err := Pull(context.Background(), open(t, t.TempDir(), mib), art.app); !errors.Is(err, errInjected) {
			t.Fatalf("got %v", err)
		}
	})
	// The layer fails only once it is stored and verified, that is when it is
	// read to be run.
	for _, op := range []string{"open", "read"} {
		t.Run("layer "+op, func(t *testing.T) {
			faulty(t)["then "+op+" "+blobDir+"/"+art.layer.Encoded()] = true
			if _, err := Pull(context.Background(), open(t, t.TempDir(), mib), art.app); !errors.Is(err, errInjected) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

type countingSource struct {
	image.Source
	resolved int
}

func (s *countingSource) Resolve(context.Context) (image.Descriptor, error) {
	s.resolved++
	return image.Descriptor{}, errInjected
}

// A cached document that is too large or cannot be read is asked for again.
func TestCacheFirstFallsBackToTheSource(t *testing.T) {
	f := faulty(t)
	c := open(t, t.TempDir(), mib)
	d, err := put(c, "document")
	if err != nil {
		t.Fatal(err)
	}
	src := &countingSource{}
	s := cacheFirst{src, c, d, 4}
	if _, err := s.Resolve(context.Background()); !errors.Is(err, errInjected) || src.resolved != 1 {
		t.Fatalf("too large: %v", err)
	}
	s.max = mib
	f["read "+blobDir+"/"+d.Encoded()] = true
	if _, err := s.Resolve(context.Background()); !errors.Is(err, errInjected) || src.resolved != 2 {
		t.Fatalf("unreadable: %v", err)
	}
}

type readThenFail struct{ io.Reader }

func (r readThenFail) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		err = errInjected
	}
	return n, err
}

func (readThenFail) Close() error { return nil }

func TestCredentialsReadFailures(t *testing.T) {
	if _, err := loadCredentials(filepath.Join(t.TempDir(), "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	valid := auths("reg.example", "u:p")
	padded := secret(t, valid+strings.Repeat(" ", maxCredentials))
	if _, err := loadCredentials(padded); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("too large: %v", err)
	}
	set(t, &openCredentials, func(string) (io.ReadCloser, error) {
		return readThenFail{strings.NewReader(valid)}, nil
	})
	if _, err := loadCredentials("x"); !errors.Is(err, errInjected) {
		t.Errorf("read: %v", err)
	}
}

func TestRunReportsAFailedHostModule(t *testing.T) {
	real := instantiateWASI
	set(t, &instantiateWASI, func(ctx context.Context, r wazero.Runtime) (api.Closer, error) {
		c, _ := real(ctx, r)
		return c, errInjected
	})
	if err := Run(context.Background(), config.App{Name: "t"}, module(t, "hello"), io.Discard); !errors.Is(err, errInjected) {
		t.Fatalf("got %v", err)
	}
}

// wazero v1.12.0 turns exit status 0 into a nil error itself, so only a
// replaced instantiation shows that Run does not depend on it.
func TestRunTakesAnExitErrorOfStatusZeroForSuccess(t *testing.T) {
	for code, ok := range map[uint32]bool{0: true, 3: false} {
		set(t, &instantiate, func(wazero.Runtime, context.Context, []byte, wazero.ModuleConfig) (api.Module, error) {
			return nil, sys.NewExitError(code)
		})
		if err := Run(context.Background(), config.App{Name: "t"}, nil, io.Discard); (err == nil) != ok {
			t.Errorf("exit status %d: %v", code, err)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errInjected }

func TestRunExitStatuses(t *testing.T) {
	a := config.App{Name: "t"}
	if err := Run(context.Background(), a, module(t, "exit0"), io.Discard); err != nil {
		t.Errorf("exit 0: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Run(ctx, a, module(t, "spin"), io.Discard); !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "stopped: ") {
		t.Errorf("canceled: %v", err)
	}
	if _, err := (&capped{w: brokenWriter{}, left: 8}).Write([]byte("x")); !errors.Is(err, errInjected) {
		t.Errorf("write: %v", err)
	}
}
