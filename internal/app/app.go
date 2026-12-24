package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/go-wasmcontainers/engine/image"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"

	"github.com/cloud-boot/guest-init/internal/config"
)

const (
	maxModuleBytes = int64(256) << 20
	// maxMemoryPages bounds the linear memory of a module: 256 MiB.
	maxMemoryPages = 4096
	// maxOutput bounds what one run writes to its log; the rest is dropped.
	maxOutput = 16 << 20
	// compileWorkers is how many goroutines compile a module. With fewer than
	// two, wazero does not look at the context while it compiles.
	compileWorkers = 2
)

// mirrorTimeout is the most one mirror is given to deliver an image.
var mirrorTimeout = 2 * time.Minute

// sourceContext bounds one of the left sources not yet tried: a mirror gets
// mirrorTimeout, and no more than its share of the time that remains. The last
// source, the registry, gets all that remains.
func sourceContext(ctx context.Context, left int) (context.Context, context.CancelFunc) {
	if left == 1 {
		return context.WithCancel(ctx)
	}
	d := mirrorTimeout
	if end, ok := ctx.Deadline(); ok {
		d = min(d, time.Until(end)/time.Duration(left))
	}
	return context.WithTimeout(ctx, d)
}

// Manager pulls and runs the apps of a document, one after the other.
type Manager struct {
	// Logf reports progress.
	Logf func(string, ...any)
	// Output calls fn with the writer that receives the stdout and stderr of
	// the app named name.
	Output func(name string, fn func(io.Writer) error) error
	// Timeout bounds the pull and the run of one app; 0 means no bound.
	Timeout time.Duration
}

// RunApps runs every app of c once, in the order of the document. A failed app
// does not keep the next ones from running.
func (m *Manager) RunApps(ctx context.Context, c *config.Config) error {
	if len(c.Apps) == 0 {
		return nil
	}
	cache, err := OpenCache(c.CacheDir, c.CacheMaxBytes, m.Logf)
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	defer cache.Close()
	var images []string
	for _, a := range c.Apps {
		r, err := config.ParseImage(a.Image)
		if err != nil {
			return fmt.Errorf("app %q: %w", a.Name, err)
		}
		images = append(images, r.Digest.Encoded())
	}
	if err := cache.Configure(images); err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	var errs []error
	for _, a := range c.Apps {
		if err := m.one(ctx, cache, a); err != nil {
			errs = append(errs, fmt.Errorf("app %q: %w", a.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) one(ctx context.Context, cache *Cache, a config.App) error {
	if m.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, m.Timeout)
		defer cancel()
	}
	wasm, err := Pull(ctx, cache, a)
	if err != nil {
		return fmt.Errorf("pull: %w", err)
	}
	m.Logf("app %s: running %s", a.Name, a.Image)
	return m.Output(a.Name, func(w io.Writer) error {
		return Run(ctx, a, wasm, &capped{w: w, left: maxOutput})
	})
}

// cacheFirst answers Resolve from the cache when it holds the pinned document,
// so that an image already pulled needs no network at all.
type cacheFirst struct {
	image.Source
	cache  *Cache
	digest image.Digest
	max    int64
}

func (s cacheFirst) Resolve(ctx context.Context) (image.Descriptor, error) {
	rc, err := s.cache.OpenBlob(s.digest.Encoded())
	if err != nil {
		return s.Source.Resolve(ctx)
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, s.max+1))
	if err != nil || int64(len(b)) > s.max {
		return s.Source.Resolve(ctx)
	}
	mt := image.MediaTypeOCIManifest
	if image.Sniff("", b) == image.KindIndex {
		mt = image.MediaTypeOCIIndex
	}
	return image.Descriptor{MediaType: mt, Digest: s.digest, Size: int64(len(b)), Data: b}, nil
}

// Pull returns the module of a: each blob comes from the cache, else from the
// first mirror, else from the registry, and is accepted only if it has its
// digest.
func Pull(ctx context.Context, cache *Cache, a config.App) ([]byte, error) {
	ref, err := config.ParseImage(a.Image)
	if err != nil {
		return nil, err
	}
	var transport http.RoundTripper = noDowngrade{http.DefaultTransport}
	if a.CredentialsFile != "" {
		auths, err := loadCredentials(a.CredentialsFile)
		if err != nil {
			return nil, err
		}
		transport = basicAuth{base: transport, auths: auths}
	}
	lim := image.DefaultLimits
	lim.MaxBlobBytes = min(maxModuleBytes, cache.max)
	lim.MaxImageBytes = lim.MaxBlobBytes + lim.MaxConfigBytes
	lim.MaxLayers = 1
	store, err := newStore(cache)
	if err != nil {
		return nil, err
	}
	var res *image.PullResult
	var errs []error
	// The last source is the registry itself (an empty mirror).
	sources := append(append([]string(nil), a.Mirrors...), "")
	for i, mirror := range sources {
		opt := image.RegistryOptions{Client: &http.Client{Transport: transport}, UserAgent: "guest-init"}
		if mirror != "" {
			opt.Mirrors = map[string]string{ref.Domain: mirror}
		}
		src := cacheFirst{image.NewRegistrySource(ref, opt, lim), cache, ref.Digest, lim.MaxManifestBytes}
		sctx, cancel := sourceContext(ctx, len(sources)-i)
		res, err = image.Pull(sctx, store, src, lim, nil)
		cancel()
		if err == nil {
			break
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	if res == nil {
		return nil, errors.Join(errs...)
	}
	man := res.Image.Manifest
	if len(man.Layers) != 1 || man.Layers[0].MediaType != image.MediaTypeWasmLayer {
		return nil, fmt.Errorf("%s is not a wasm artifact (want exactly one %s layer)", ref.Digest, image.MediaTypeWasmLayer)
	}
	layer := man.Layers[0].Digest
	rc, err := cache.OpenBlob(layer.Encoded())
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, lim.MaxBlobBytes+1))
	if err != nil {
		return nil, err
	}
	// The bytes that are run are the bytes that are checked.
	if image.FromBytes(b) != layer {
		return nil, fmt.Errorf("%w: %s", image.ErrDigest, layer)
	}
	return b, nil
}

// Run executes a WASI preview 1 module: arguments, environment, stdout and
// stderr, the clocks and randomness of the host. No file system and no network.
//
// Compiled code stays in memory. wazero checks a persistent compilation cache
// with CRC32-C only, so whoever writes it injects native code into this
// process: it must never live on the cache volume.
//
// The context bounds the compilation too, between two functions of the module.
func Run(ctx context.Context, a config.App, wasm []byte, out io.Writer) (err error) {
	ctx = experimental.WithCompilationWorkers(ctx, compileWorkers)
	r := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().
		WithMemoryLimitPages(maxMemoryPages).
		WithCloseOnContextDone(true))
	defer r.Close(context.Background())
	if _, err := instantiateWASI(ctx, r); err != nil {
		return err
	}
	mc := wazero.NewModuleConfig().
		WithStdout(out).WithStderr(out).
		WithArgs(append([]string{a.Name}, a.Args...)...).
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().
		WithRandSource(rand.Reader)
	keys := make([]string, 0, len(a.Env))
	for k := range a.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		mc = mc.WithEnv(k, a.Env[k])
	}
	_, err = instantiate(r, ctx, wasm, mc)
	var exit *sys.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 0 {
		return nil
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("stopped: %w", ctx.Err())
	}
	return err
}

// capped drops what is written past left bytes.
type capped struct {
	w    io.Writer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	q := p[:min(len(p), c.left)]
	c.left -= len(q)
	if len(q) > 0 {
		if _, err := c.w.Write(q); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
