// Package app pulls the applications of the `app` blocks into a verified,
// bounded content cache and runs them (EXPERIMENTAL).
package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-wasmcontainers/engine/image"
)

// ErrQuota is wrapped when a blob does not fit beside the pinned ones.
var ErrQuota = errors.New("cache quota exceeded")

const (
	blobDir  = "blobs/sha256"
	tmpDir   = "tmp"
	pinsFile = "pins.json"
	maxPins  = 1 << 20
	// markerFile says that a directory is a cache of this agent, which may
	// remove what is in it.
	markerFile = "guest-init-cache"
	// lostFound is what the root of a fresh ext file system holds.
	lostFound = "lost+found"
)

// pins names the images, by configured digest, of the current and of the
// previous configuration. It is all the volume is asked to remember: the blobs
// of an image are read from its documents, checked against their digest.
type pins struct {
	Current  []string
	Previous []string
}

// Cache is an image.Backend over one directory, confined by os.Root. The
// directory is not trusted (it may be a pre-seeded volume): a blob is only
// handed out after its sha256 was checked in this process, what is parsed or
// run is checked again on read (image.Pull for documents, Pull for the
// module), and a blob that does not match its name is removed, so that it is
// fetched again. Nothing executable is ever read from it unverified.
type Cache struct {
	root dirFS
	dir  string
	max  int64
	logf func(string, ...any)

	mu       sync.Mutex
	used     int64
	verified map[string]bool
	touched  map[string]bool
	pins     pins
}

var _ image.Backend = (*Cache)(nil)

// OpenCache opens (creating if needed) the cache in dir, bounded to max bytes
// of blobs. dir must be a real directory, on unix owned by the effective user
// and writable by nobody else: it holds code that will be run. It must be a
// cache already (it has markerFile) or be empty, but for lost+found.
func OpenCache(dir string, max int64, logf func(string, ...any)) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fi, err := lstat(dir)
	if err != nil {
		return nil, err
	}
	if err := vetDir(fi, dir); err != nil {
		return nil, err
	}
	root, err := openRoot(dir)
	if err != nil {
		return nil, err
	}
	c := &Cache{root: root, dir: dir, max: max, logf: logf, verified: map[string]bool{}, touched: map[string]bool{}}
	if err := c.init(fi); err != nil {
		root.Close()
		return nil, err
	}
	return c, nil
}

func (c *Cache) init(before os.FileInfo) error {
	now, err := c.root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(before, now) {
		return fmt.Errorf("cache directory %s changed while it was opened: refused", c.dir)
	}
	if err := c.claim(); err != nil {
		return err
	}
	for _, d := range []string{blobDir, tmpDir} {
		if err := c.root.MkdirAll(d, 0o700); err != nil {
			return err
		}
		fi, err := c.root.Lstat(d)
		if err != nil {
			return err
		}
		if err := vetDir(fi, path.Join(c.dir, d)); err != nil {
			return err
		}
	}
	// One agent writes the cache: what is left in tmp is from a dead run.
	es, err := fs.ReadDir(c.root.FS(), tmpDir)
	if err != nil {
		return err
	}
	for _, e := range es {
		_ = c.root.RemoveAll(path.Join(tmpDir, e.Name()))
	}
	blobs, err := c.blobs()
	if err != nil {
		return err
	}
	for _, b := range blobs {
		c.used += b.size
	}
	c.loadPins()
	return nil
}

// claim makes sure the directory is this agent's to empty: it has the marker,
// or it has nothing and gets it. Nothing is removed before.
func (c *Cache) claim() error {
	fi, err := c.root.Lstat(markerFile)
	if err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s in %s is not a regular file: refused", markerFile, c.dir)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	es, err := fs.ReadDir(c.root.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range es {
		if e.Name() != lostFound {
			return fmt.Errorf("%s is not empty and has no %s file, so it is not a cache of guest-init: refused", c.dir, markerFile)
		}
	}
	return c.root.WriteFile(markerFile, nil, 0o600)
}

// Close releases the directory.
func (c *Cache) Close() error { return c.root.Close() }

type blobInfo struct {
	hex   string
	size  int64
	mtime time.Time
}

func (c *Cache) blobs() ([]blobInfo, error) {
	es, err := fs.ReadDir(c.root.FS(), blobDir)
	if err != nil {
		return nil, err
	}
	var out []blobInfo
	for _, e := range es {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() || !validHex(e.Name()) {
			continue
		}
		out = append(out, blobInfo{e.Name(), fi.Size(), fi.ModTime()})
	}
	return out, nil
}

func validHex(s string) bool {
	if len(s) != 2*sha256.Size {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// HasBlob implements image.Backend: true only for a blob whose content has the
// digest of its name.
func (c *Cache) HasBlob(h string) bool {
	if !validHex(h) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p := path.Join(blobDir, h)
	fi, err := c.root.Lstat(p)
	if err != nil {
		delete(c.verified, h)
		return false
	}
	if !fi.Mode().IsRegular() || (!c.verified[h] && !c.matches(p, h)) {
		c.logf("cache: blob %s is corrupted: removed, to be fetched again", h)
		c.remove(h)
		return false
	}
	c.use(h)
	return true
}

// use records that h was just needed. mu is held.
func (c *Cache) use(h string) {
	c.verified[h] = true
	c.touched[h] = true
	now := time.Now()
	_ = c.root.Chtimes(path.Join(blobDir, h), now, now) // the LRU order
}

func (c *Cache) matches(p, h string) bool {
	f, err := c.root.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, io.LimitReader(f, c.max+1)); err != nil {
		return false
	}
	return hex.EncodeToString(sum.Sum(nil)) == h
}

func (c *Cache) remove(h string) {
	p := path.Join(blobDir, h)
	if fi, err := c.root.Lstat(p); err == nil && c.root.RemoveAll(p) == nil && fi.Mode().IsRegular() {
		c.used -= fi.Size()
	}
	delete(c.verified, h)
}

// OpenBlob implements image.Backend.
func (c *Cache) OpenBlob(h string) (io.ReadCloser, error) {
	if !c.HasBlob(h) {
		return nil, image.ErrNotFound
	}
	return c.root.Open(path.Join(blobDir, h))
}

// PutBlob implements image.Backend. r is the Store's verifying reader: the blob
// appears under its name only when r ended without error. The cache may exceed
// its quota by one blob while that blob is being written.
func (c *Cache) PutBlob(h string, r io.Reader) (err error) {
	if !validHex(h) {
		return fmt.Errorf("bad blob name %q", h)
	}
	var rnd [12]byte
	rand.Read(rnd[:])
	tmp := path.Join(tmpDir, hex.EncodeToString(rnd[:]))
	f, err := c.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		_ = c.root.Remove(tmp) // gone already after the rename
	}()
	n, err := io.Copy(f, io.LimitReader(r, c.max+1))
	if err != nil {
		return err
	}
	if n > c.max {
		return fmt.Errorf("%w: blob %s is larger than %d bytes", ErrQuota, h, c.max)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(h)
	if err := c.evict(n); err != nil {
		return err
	}
	if err := c.root.Rename(tmp, path.Join(blobDir, h)); err != nil {
		return err
	}
	c.used += n
	c.use(h)
	return nil
}

// pinned is the blobs used by this process and those of the named images. A
// blob that is absent or does not have the digest of its name is not one. mu is
// held.
func (c *Cache) pinned(images []string) map[string]bool {
	p := &pinning{cache: c, keep: map[string]bool{}, sound: map[string]bool{}, read: map[string]bool{}}
	for h := range c.touched {
		p.keep[h] = true
	}
	for _, h := range images {
		p.image(h, 1)
	}
	return p.keep
}

// pinning collects the blobs of images, checking and reading each only once
// however often the pin file or an index names it.
type pinning struct {
	cache *Cache
	keep  map[string]bool
	sound map[string]bool // the answer of blob
	read  map[string]bool // the documents already read
}

// blob keeps h if it is there and sound, and says so.
func (p *pinning) blob(h string) bool {
	if ok, done := p.sound[h]; done {
		return ok
	}
	c := p.cache
	name := path.Join(blobDir, h)
	ok := false
	if validHex(h) {
		fi, err := c.root.Lstat(name)
		ok = err == nil && fi.Mode().IsRegular() && (c.verified[h] || c.matches(name, h))
	}
	p.sound[h] = ok
	if ok {
		c.verified[h] = true
		p.keep[h] = true
	}
	return ok
}

// image keeps the document h, the config and layers it names and, depth levels
// down, the manifests of an index.
func (p *pinning) image(h string, depth int) {
	if !p.blob(h) || p.read[h] {
		return
	}
	p.read[h] = true
	f, err := p.cache.root.Open(path.Join(blobDir, h))
	if err != nil {
		return
	}
	defer f.Close()
	type ref struct {
		Digest string `json:"digest"`
	}
	var doc struct {
		Config    ref   `json:"config"`
		Layers    []ref `json:"layers"`
		Manifests []ref `json:"manifests"`
	}
	// What is longer than a manifest may be is cut, and then does not parse.
	if json.NewDecoder(io.LimitReader(f, image.DefaultLimits.MaxManifestBytes)).Decode(&doc) != nil {
		return
	}
	encoded := func(r ref) string { return strings.TrimPrefix(r.Digest, "sha256:") }
	for _, r := range append(doc.Layers, doc.Config) {
		p.blob(encoded(r))
	}
	if depth > 0 {
		for _, r := range doc.Manifests {
			p.image(encoded(r), depth-1)
		}
	}
}

// evict removes the least recently used blobs until need more bytes fit: first
// those no image needs, then also those of the previous configuration only.
// What the current one needs stays. mu is held.
func (c *Cache) evict(need int64) error {
	if c.used+need <= c.max {
		return nil
	}
	blobs, err := c.blobs()
	if err != nil {
		return err
	}
	sort.Slice(blobs, func(i, j int) bool { return blobs[i].mtime.Before(blobs[j].mtime) })
	for _, images := range [][]string{slices.Concat(c.pins.Current, c.pins.Previous), c.pins.Current} {
		keep := c.pinned(images)
		for _, b := range blobs {
			if c.used+need <= c.max {
				return nil
			}
			if !keep[b.hex] {
				c.remove(b.hex)
			}
		}
	}
	if c.used+need > c.max {
		return fmt.Errorf("%w: %d bytes do not fit in %d beside the pinned images", ErrQuota, need, c.max)
	}
	return nil
}

// DeleteBlob implements image.Backend.
func (c *Cache) DeleteBlob(h string) error {
	if !validHex(h) {
		return fmt.Errorf("bad blob name %q", h)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(h)
	return nil
}

// ListBlobs implements image.Backend.
func (c *Cache) ListBlobs() ([]string, error) {
	blobs, err := c.blobs()
	var out []string
	for _, b := range blobs {
		out = append(out, b.hex)
	}
	return out, err
}

// LoadRefs implements image.Backend. Images are named by digest only, so the
// name table is not kept.
func (c *Cache) LoadRefs() ([]byte, error) { return nil, nil }

// SaveRefs implements image.Backend.
func (c *Cache) SaveRefs([]byte) error { return nil }

// loadPins reads the pin file. An unreadable one is replaced: it only guides
// eviction, never what is trusted.
func (c *Cache) loadPins() {
	f, err := c.root.Open(pinsFile)
	if err != nil {
		return
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxPins+1))
	var p pins
	if err != nil || len(b) > maxPins || json.Unmarshal(b, &p) != nil {
		c.logf("cache: %s is unreadable: ignored", pinsFile)
		return
	}
	c.pins = p
}

func (c *Cache) savePins() error {
	b, err := marshalPins(c.pins)
	if err != nil {
		return err
	}
	tmp := path.Join(tmpDir, pinsFile)
	if err := c.root.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return c.root.Rename(tmp, pinsFile)
}

// Configure declares the images (encoded digests) of the configuration about to
// be applied. When they differ from the current ones, those become the previous
// ones.
func (c *Cache) Configure(images []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := slices.Clone(images)
	slices.Sort(next)
	next = slices.Compact(next)
	if !slices.Equal(next, c.pins.Current) {
		c.pins.Previous = c.pins.Current
		c.pins.Current = next
	}
	return c.savePins()
}
