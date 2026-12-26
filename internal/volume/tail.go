package volume

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"time"
)

// zeroRange is zero for the bytes of the raw device from off up to end. A short
// device, a read error or the end of ctx is a refusal too. On a raw device both
// bounds must be multiples of the sector size.
func (m *Manager) zeroRange(ctx context.Context, dev string, off, end uint64) error {
	if off > end || end > math.MaxInt64 {
		return fmt.Errorf("%s: bad range %d to %d", dev, off, end)
	}
	f, err := os.Open(m.Root + dev)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no device node %s (on bsd.rd: run \"sh MAKEDEV <disk>\" in /dev)", dev)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	r := io.NewSectionReader(f, int64(off), int64(end-off))
	buf := make([]byte, 64<<10)
	for done := off; done < end; {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := buf
		if left := end - done; left < uint64(len(b)) {
			b = b[:left]
		}
		if _, err := io.ReadFull(r, b); err != nil {
			return fmt.Errorf("%s: read at byte %d: %w", dev, done, err)
		}
		for i, c := range b {
			if c != 0 {
				return fmt.Errorf("%s: %w at byte %d", dev, errNotBlank, done+uint64(i))
			}
		}
		done += uint64(len(b))
	}
	return nil
}

// freeTail requires every byte from the end of partition a to the end of the
// disk to be zero. A label that lists one partition does not say that the rest
// is free: the kernel leaves GPT partitions of a type it does not know out of
// the label (sys/kern/subr_disk.c, spoofgpt), and the editor script of grow
// discards the bounds of the OpenBSD area. parseLabel keeps the partition
// inside the disk and the size of the disk within int64.
func (m *Manager) freeTail(ctx context.Context, d Disk, a Part, limit time.Duration) error {
	m.logf("volume: reading the end of %s, after partition a", d.Name)
	scan, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := m.zeroRange(scan, m.raw(d, 'c'), (a.Offset+a.Size)*d.SectorSize, d.Size()); err != nil {
		return fmt.Errorf("not growing %s: the space after partition \"a\" is not known to be free: %w", d.Name, err)
	}
	return nil
}
