package app

// The calls of this package that can fail for reasons no test can provoke from
// outside (a full or failing disk, a swapped directory) go through here, so
// that the refusals which follow them are exercised. Tests replace them;
// nothing else does.

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/go-wasmcontainers/engine/image"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// file is what the cache does with an open file.
type file interface {
	io.ReadWriteCloser
	Sync() error
}

// dirFS is what the cache does with its directory: an *os.Root, see osRoot.
type dirFS interface {
	Stat(name string) (os.FileInfo, error)
	Lstat(name string) (os.FileInfo, error)
	MkdirAll(name string, perm fs.FileMode) error
	FS() fs.FS
	RemoveAll(name string) error
	Chtimes(name string, atime, mtime time.Time) error
	Open(name string) (file, error)
	OpenFile(name string, flag int, perm fs.FileMode) (file, error)
	Remove(name string) error
	Rename(oldname, newname string) error
	WriteFile(name string, data []byte, perm fs.FileMode) error
	Close() error
}

type osRoot struct{ *os.Root }

func (r osRoot) Open(name string) (file, error) { return r.Root.Open(name) }

func (r osRoot) OpenFile(name string, flag int, perm fs.FileMode) (file, error) {
	return r.Root.OpenFile(name, flag, perm)
}

var (
	lstat    = os.Lstat
	openRoot = func(dir string) (dirFS, error) {
		r, err := os.OpenRoot(dir)
		return osRoot{r}, err
	}
	marshalPins     = json.Marshal
	openCredentials = func(p string) (io.ReadCloser, error) { return openSecret(p) }
	newStore        = image.NewStore
	instantiateWASI = wasi_snapshot_preview1.Instantiate
	instantiate     = wazero.Runtime.InstantiateWithConfig
)
