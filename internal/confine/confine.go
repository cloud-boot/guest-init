// Package confine performs file operations that cannot leave a root directory.
//
// Every path a caller hands over (a write_files entry, a home directory read
// from passwd) is untrusted. The root is held as an *os.Root, so a ".." or a
// symlink that would leave it is refused by the operating system call itself
// and not by string checks racing against the filesystem. On top of that the
// final component is never allowed to be a symlink: replacing a link by a file
// is refused rather than followed.
package confine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// ErrSymlink is returned when the final component of a write target is a symlink.
var ErrSymlink = errors.New("confine: refusing to write through a symlink")

// ErrTooLarge is returned when a read exceeds its cap.
var ErrTooLarge = errors.New("confine: file exceeds the size cap")

// afterTempWrite is a test seam: what the owner of the directory does once the
// temporary file is written must not reach another file.
var afterTempWrite func()

// statFile is a test seam over fstat(2).
var statFile = (*os.File).Stat

// syncFile and syncDirOf are test seams over fsync(2).
var (
	syncFile  = (*os.File).Sync
	syncDirOf = syncDir
)

// Root is a directory under which all operations are confined.
type Root struct {
	r   *os.Root
	dir string
}

// Open opens dir as a confinement root.
func Open(dir string) (*Root, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Root{r: r, dir: dir}, nil
}

// Sub opens the directory p of the root as a root of its own: later operations
// are relative to that directory and cannot leave it, whatever is swapped above.
func (r *Root) Sub(p string) (*Root, error) {
	// Abs validates p (the one home of that check); rel cannot then fail.
	abs, err := r.Abs(p)
	if err != nil {
		return nil, err
	}
	name, _ := rel(p)
	// Opened THROUGH the parent root, never from a host path: an absolute
	// symlink on the way is resolved against the parent, not the host.
	sub, err := r.r.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Root{r: sub, dir: abs}, nil
}

// Close releases the root.
func (r *Root) Close() error { return r.r.Close() }

// Dir returns the directory the root was opened on.
func (r *Root) Dir() string { return r.dir }

// Clean validates an absolute, slash-separated path and returns its cleaned
// form. A path that is relative, empty, holds a NUL byte or a ".." element is
// refused outright, not silently repaired: "/a/../b" is a sign of an attack or
// of a mistake, and neither deserves a guess.
func Clean(p string) (string, error) {
	if p == "" || p[0] != '/' {
		return "", fmt.Errorf("confine: path %q is not absolute", p)
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("confine: path holds a NUL byte")
	}
	for _, el := range strings.Split(p, "/") {
		if el == ".." {
			return "", fmt.Errorf("confine: path %q holds a .. element", p)
		}
	}
	return path.Clean(p), nil
}

// rel turns a validated absolute path into the name os.Root wants.
func rel(p string) (string, error) {
	c, err := Clean(p)
	if err != nil {
		return "", err
	}
	if c == "/" {
		return ".", nil
	}
	return c[1:], nil
}

// Abs returns the real filesystem path of an in-root path (for exec).
func (r *Root) Abs(p string) (string, error) {
	c, err := Clean(p)
	if err != nil {
		return "", err
	}
	// For a root of "/" TrimRight yields "" and the result is c itself.
	return strings.TrimRight(r.dir, "/") + c, nil
}

// Lstat is os.Lstat inside the root.
func (r *Root) Lstat(p string) (fs.FileInfo, error) {
	n, err := rel(p)
	if err != nil {
		return nil, err
	}
	return r.r.Lstat(n)
}

// Readlink is os.Readlink inside the root: the target as written, unresolved.
func (r *Root) Readlink(p string) (string, error) {
	n, err := rel(p)
	if err != nil {
		return "", err
	}
	return r.r.Readlink(n)
}

// ReadFile reads a regular file, refusing one larger than max bytes.
func (r *Root) ReadFile(p string, max int64) ([]byte, error) {
	n, err := rel(p)
	if err != nil {
		return nil, err
	}
	f, err := r.r.Open(n)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w: %s (cap %d)", ErrTooLarge, p, max)
	}
	return b, nil
}

// ReadVetted reads like ReadFile what vet accepts: vet and the test for a
// regular file see the open descriptor, so what they accept is what is read.
// flag is added to O_RDONLY.
func (r *Root) ReadVetted(p string, max int64, flag int, vet func(fs.FileInfo) error) ([]byte, error) {
	n, err := rel(p)
	if err != nil {
		return nil, err
	}
	f, err := r.r.OpenFile(n, os.O_RDONLY|flag, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := statFile(f)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("confine: %s is not a regular file", p)
	}
	if err := vet(fi); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w: %s (cap %d)", ErrTooLarge, p, max)
	}
	return b, nil
}

// Stat describes the directory the root holds open.
func (r *Root) Stat() (fs.FileInfo, error) { return r.r.Stat(".") }

// ChownSelf changes the ownership of the directory the root holds open.
func (r *Root) ChownSelf(uid, gid int) error {
	d, err := r.r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Chown(uid, gid)
}

// ReadDir lists a directory.
func (r *Root) ReadDir(p string) ([]fs.DirEntry, error) {
	n, err := rel(p)
	if err != nil {
		return nil, err
	}
	d, err := r.r.Open(n)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}

// MkdirAll creates a directory chain.
func (r *Root) MkdirAll(p string, perm fs.FileMode) error {
	n, err := rel(p)
	if err != nil {
		return err
	}
	return r.r.MkdirAll(n, perm)
}

// Remove deletes a file.
func (r *Root) Remove(p string) error {
	n, err := rel(p)
	if err != nil {
		return err
	}
	return r.r.Remove(n)
}

// Replace is Rename for a file that must survive a power cut whole: its bytes
// are synced before it takes the name, the directory of newp after.
func (r *Root) Replace(oldp, newp string) error {
	o, err := rel(oldp)
	if err != nil {
		return err
	}
	n, err := rel(newp)
	if err != nil {
		return err
	}
	// Open for writing: Windows flushes no other handle.
	f, err := r.r.OpenFile(o, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	err = syncFile(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := r.r.Rename(o, n); err != nil {
		return err
	}
	return syncDirOf(r.r, path.Dir(n))
}

// Rename moves oldp to newp inside the root, replacing newp.
func (r *Root) Rename(oldp, newp string) error {
	o, err := rel(oldp)
	if err != nil {
		return err
	}
	n, err := rel(newp)
	if err != nil {
		return err
	}
	return r.r.Rename(o, n)
}

// Chown changes ownership without following a final symlink.
func (r *Root) Chown(p string, uid, gid int) error {
	n, err := rel(p)
	if err != nil {
		return err
	}
	return lchown(r.r, n, uid, gid)
}

// WriteFile atomically replaces p with data: parents are created (0755), the
// bytes go to a temporary sibling, then are renamed over the target. A target
// that is a symlink or a directory is refused.
func (r *Root) WriteFile(p string, data []byte, perm fs.FileMode) error {
	return r.WriteFileOwned(p, data, perm, -1, -1)
}

// WriteFileOwned is WriteFile for a file of uid and gid (-1 keeps ours). Owner
// and mode are set on the descriptor of the temporary file, before the rename:
// by name they would reach whatever the owner of the directory puts there.
func (r *Root) WriteFileOwned(p string, data []byte, perm fs.FileMode, uid, gid int) error {
	n, err := rel(p)
	if err != nil {
		return err
	}
	if n == "." {
		return errors.New("confine: cannot write the root itself")
	}
	if fi, err := r.r.Lstat(n); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlink, p)
		}
		if fi.IsDir() {
			return fmt.Errorf("confine: %s is a directory", p)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if dir := path.Dir(n); dir != "." {
		if err := r.r.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path.Join(path.Dir(n), "."+path.Base(n)+".guest-init.tmp")
	_ = r.r.Remove(tmp)
	f, err := r.r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if afterTempWrite != nil {
		afterTempWrite()
	}
	// The owner first: a change of owner clears the set-id bits.
	if werr == nil && (uid >= 0 || gid >= 0) {
		werr = f.Chown(uid, gid)
	}
	if werr == nil {
		// OpenFile applies the umask; make the mode exact.
		werr = f.Chmod(perm)
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = r.r.Rename(tmp, n)
	}
	if werr != nil {
		_ = r.r.Remove(tmp)
	}
	return werr
}
