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
	"sort"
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
)

// pinSet maps the configured digest of an image to the blobs it needs.
type pinSet map[string][]string

// pins names what eviction never removes: the images of the current and of the
// previous configuration.
type pins struct {
	Current  pinSet
	Previous pinSet
}

// Cache is an image.Backend over one directory, confined by os.Root. The
// directory is not trusted (it may be a pre-seeded volume): a blob is only
// handed out after its sha256 was checked in this process, what is parsed or
// run is checked again on read (image.Pull for documents, Pull for the
// module), and a blob that does not match its name is removed, so that it is
// fetched again. Nothing executable is ever read from it unverified.
type Cache struct {
	root *os.Root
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
// and writable by nobody else: it holds code that will be run.
func OpenCache(dir string, max int64, logf func(string, ...any)) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if err := vetDir(fi, dir); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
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

// pinned is every blob eviction must keep. mu is held.
func (c *Cache) pinned() map[string]bool {
	keep := map[string]bool{}
	for h := range c.touched {
		keep[h] = true
	}
	for _, set := range []pinSet{c.pins.Current, c.pins.Previous} {
		for img, closure := range set {
			keep[img] = true
			for _, h := range closure {
				keep[h] = true
			}
		}
	}
	return keep
}

// evict removes the least recently used unpinned blobs until need more bytes
// fit. mu is held.
func (c *Cache) evict(need int64) error {
	if c.used+need <= c.max {
		return nil
	}
	blobs, err := c.blobs()
	if err != nil {
		return err
	}
	sort.Slice(blobs, func(i, j int) bool { return blobs[i].mtime.Before(blobs[j].mtime) })
	keep := c.pinned()
	for _, b := range blobs {
		if c.used+need <= c.max {
			break
		}
		if !keep[b.hex] {
			c.remove(b.hex)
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
	b, err := json.Marshal(c.pins)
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
	next := pinSet{}
	same := len(c.pins.Current) > 0
	for _, h := range images {
		cur, ok := c.pins.Current[h]
		if !ok {
			same = false
			cur = c.pins.Previous[h]
		}
		next[h] = cur
	}
	if !same || len(next) != len(c.pins.Current) {
		c.pins.Previous = c.pins.Current
	}
	c.pins.Current = next
	return c.savePins()
}

// Pin records the blobs of one configured image.
func (c *Cache) Pin(img string, closure []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pins.Current == nil {
		c.pins.Current = pinSet{}
	}
	c.pins.Current[img] = closure
	return c.savePins()
}
