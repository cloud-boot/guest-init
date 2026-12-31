package datasource

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/cloud-boot/guest-init/internal/confine"
	fat32 "github.com/go-filesystems/fat32"
	filesystem "github.com/go-filesystems/interface"
	"github.com/go-filesystems/iso9660"
)

// ConfigDriveLabel is the volume label Nova gives the config drive.
const ConfigDriveLabel = "config-2"

// ConfigDrive reads the tree from a config drive: either a directory where one
// is already mounted (Dir), or the first block device in Devices that holds a
// volume labelled config-2. Nova's config_drive_format option is iso9660
// (default) or vfat; both are read here without mounting anything.
type ConfigDrive struct {
	Dir     string
	Devices []string
}

// Name implements Source.
func (c *ConfigDrive) Name() string { return "config-drive" }

// Fetch implements Source.
func (c *ConfigDrive) Fetch(ctx context.Context) (*Data, error) {
	if c.Dir != "" {
		root, err := confine.Open(c.Dir)
		if err != nil {
			return nil, fmt.Errorf("config-drive: %w", err)
		}
		defer root.Close()
		return load(ctx, c.Name(), dirTree{root})
	}
	var errs []error
	for _, dev := range c.Devices {
		d, err := fetchDevice(ctx, c.Name(), dev)
		if err == nil {
			return d, nil
		}
		if !errors.Is(err, errNoDrive) {
			errs = append(errs, fmt.Errorf("%s: %w", dev, err))
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("config-drive: %w", errors.Join(errs...))
	}
	return nil, fmt.Errorf("config-drive: no device labelled %q among %v", ConfigDriveLabel, c.Devices)
}

var errNoDrive = errors.New("not a config drive")

func fetchDevice(ctx context.Context, name, dev string) (*Data, error) {
	f, err := os.Open(dev)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNoDrive
		}
		return nil, err
	}
	defer f.Close()
	// A block device reports no size through Stat; seeking to the end does.
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	st, err := statDevice(f)
	if err != nil {
		return nil, err
	}
	return OpenImage(ctx, name, f, driveSize(size, st.Mode()))
}

// statDevice is a variable so a test can make it fail: an open file cannot be
// made to refuse fstat from outside.
var statDevice = (*os.File).Stat

// maxDriveSize bounds a device that does not tell its size.
const maxDriveSize = 1 << 30

// driveSize corrects the size found by seeking: OpenBSD answers 0 for a disk
// device, which would hide every config drive. Reads past the real end fail.
func driveSize(size int64, mode fs.FileMode) int64 {
	if size == 0 && mode&fs.ModeDevice != 0 {
		return maxDriveSize
	}
	return size
}

// OpenImage detects an iso9660 or FAT volume labelled config-2 in r and loads
// the tree from it. It returns errNoDrive-wrapped errors for other volumes.
func OpenImage(ctx context.Context, name string, r io.ReaderAt, size int64) (*Data, error) {
	if size <= 0 {
		return nil, errNoDrive
	}
	if iso, err := iso9660.Open(r, size); err == nil {
		defer iso.Close()
		if !labelMatches(iso.Volume().VolumeID) {
			return nil, errNoDrive
		}
		return load(ctx, name, fsTree{iso})
	}
	if f, err := fat32.OpenReader(r, size); err == nil {
		defer f.Close()
		lr, ok := f.(filesystem.LabelReader)
		if !ok || !labelMatches(lr.Label()) {
			return nil, errNoDrive
		}
		return load(ctx, name, fsTree{f})
	}
	return nil, errNoDrive
}

// labelMatches compares case-insensitively: FAT stores labels in upper case.
func labelMatches(l string) bool {
	// A plain ISO 9660 builder restricts volume ids to d-characters and turns
	// "-" into "_"; accept both spellings.
	return strings.EqualFold(strings.ReplaceAll(strings.TrimSpace(l), "_", "-"), ConfigDriveLabel)
}

// dirTree serves a mounted directory.
type dirTree struct{ r *confine.Root }

func (t dirTree) Versions(context.Context) ([]string, error) {
	es, err := t.r.ReadDir("/openstack")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out, nil
}

func (t dirTree) Get(_ context.Context, v, file string, max int64) ([]byte, error) {
	b, err := t.r.ReadFile("/openstack/"+v+"/"+file, max)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

// fsTree serves a go-filesystems driver.
type fsTree struct{ fs filesystem.Filesystem }

func (t fsTree) Versions(context.Context) ([]string, error) {
	dir := "/openstack"
	if _, err := t.fs.Stat(dir); err != nil {
		rp, rerr := t.resolve(dir)
		if rerr != nil {
			return nil, err
		}
		dir = rp
	}
	es, err := t.fs.ListDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range es {
		out = append(out, strings.ToLower(isoName(e.Name())))
	}
	return out, nil
}

// isoName strips the ";1" version suffix and a trailing dot that plain
// ISO 9660 (no Rock Ridge) puts on names.
func isoName(n string) string {
	if i := strings.IndexByte(n, ';'); i >= 0 {
		n = n[:i]
	}
	return strings.TrimSuffix(n, ".")
}

// resolve finds p component by component, case-insensitively and ignoring the
// plain-ISO decorations: a volume mastered without Rock Ridge stores
// "META_DATA.JSON;1" where Nova wrote meta_data.json.
func (t fsTree) resolve(p string) (string, error) {
	cur := ""
	for _, comp := range strings.Split(strings.Trim(p, "/"), "/") {
		dir := cur
		if dir == "" {
			dir = "/"
		}
		es, err := t.fs.ListDir(dir)
		if err != nil {
			return "", err
		}
		found := false
		for _, e := range es {
			if n := e.Name(); n == comp || strings.EqualFold(isoName(n), comp) {
				cur += "/" + n
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("%s: %w", p, fs.ErrNotExist)
		}
	}
	return cur, nil
}

func (t fsTree) Get(_ context.Context, v, file string, max int64) ([]byte, error) {
	p := "/openstack/" + v + "/" + file
	st, err := t.fs.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		if rp, rerr := t.resolve(p); rerr == nil {
			p = rp
			st, err = t.fs.Stat(p)
		}
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	// The cap is checked on the size the filesystem declares, before any read:
	// a hostile image must not be able to make ReadFile allocate its claim.
	if st.Size() > uint64(max) {
		return nil, fmt.Errorf("%s: %w: %d bytes (cap %d)", p, confine.ErrTooLarge, st.Size(), max)
	}
	b, err := t.fs.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err == nil && int64(len(b)) > max {
		return nil, fmt.Errorf("%s: %w", p, confine.ErrTooLarge)
	}
	return b, err
}
