package grow

import (
	"encoding/binary"
	"io"
	"math/bits"
)

// The FFS superblock, as far as growing needs it: offsets in OpenBSD's struct fs
// (sys/ufs/ffs/fs.h). Only little-endian filesystems are recognised.
const (
	sbSize    = 8192  // SBLOCKSIZE
	sbOffUFS1 = 8192  // SBLOCK_UFS1
	sbOffUFS2 = 65536 // SBLOCK_UFS2
	magicUFS1 = 0x011954
	magicUFS2 = 0x19540119
	// flagUpdated in fs_ffs1_flags says that an FFS1 superblock keeps its size
	// in the 64-bit fs_size.
	flagUpdated = 0x80

	offFFS1Size  = 36
	offNCG       = 44
	offBSize     = 48
	offFSize     = 52
	offFrag      = 56
	offFsbtodb   = 100
	offFPG       = 188
	offClean     = 209
	offFFS1Flags = 211
	offSblockloc = 1000
	offSize      = 1080
	offMagic     = 1372
)

// superblock is a filesystem's own idea of its size.
type superblock struct {
	frags uint64 // fs_size, in fragments
	fsize uint64 // bytes in a fragment
	fpg   uint64 // fragments in a cylinder group
	clean bool   // fs_clean: never set while mounted read-write
}

// grownFrags is the size growfs(8) would give the filesystem in a partition of
// the given sectors. OpenBSD's growfs compares what is left over in the last
// cylinder group with an absolute fragment address, so it only ever grows to a
// whole number of groups; a filesystem short of its partition by less than one
// group is as large as it gets.
func (s superblock) grownFrags(partSectors uint64) uint64 {
	frags := partSectors / (s.fsize / sectorSize)
	return frags - frags%s.fpg
}

// readSuperblock reads the superblock of the partition of partSectors sectors
// at partStart, both already bounded by the size of the disk.
func readSuperblock(r io.ReaderAt, partStart, partSectors uint64) (superblock, error) {
	b := make([]byte, sbSize)
	for _, at := range []uint64{sbOffUFS2, sbOffUFS1} {
		if partSectors < (at+sbSize)/sectorSize {
			continue
		}
		if _, err := r.ReadAt(b, int64(partStart*sectorSize+at)); err != nil {
			return superblock{}, refuse("cannot read a superblock: %v", err)
		}
		le := binary.LittleEndian
		switch le.Uint32(b[offMagic:]) {
		case magicUFS2:
			if le.Uint64(b[offSblockloc:]) != at {
				continue // a copy, or the remains of another filesystem
			}
		case magicUFS1:
			// At 65536 it is the first copy of an FFS1 superblock.
			if at != sbOffUFS1 {
				continue
			}
		default:
			continue
		}
		return parseSuperblock(b, partSectors)
	}
	return superblock{}, refuse("no FFS superblock")
}

// parseSuperblock checks the sizes of a superblock of at least [sbSize] bytes
// whose magic number is already known. Nothing on disk is trusted.
func parseSuperblock(b []byte, partSectors uint64) (superblock, error) {
	le := binary.LittleEndian
	bsize := le.Uint32(b[offBSize:])
	fsize := le.Uint32(b[offFSize:])
	frag := le.Uint32(b[offFrag:])
	fsbtodb := le.Uint32(b[offFsbtodb:])
	fpg := le.Uint32(b[offFPG:])
	ncg := le.Uint32(b[offNCG:])
	if !powerOfTwo(bsize, 4096, 65536) || !powerOfTwo(fsize, sectorSize, bsize) ||
		frag != bsize/fsize || frag > 8 ||
		fsbtodb != uint32(bits.TrailingZeros32(fsize/sectorSize)) {
		return superblock{}, refuse("inconsistent superblock: block %d, fragment %d, frag %d, fsbtodb %d", bsize, fsize, frag, fsbtodb)
	}

	var size uint64
	if le.Uint32(b[offMagic:]) == magicUFS1 && b[offFFS1Flags]&flagUpdated == 0 {
		size = uint64(le.Uint32(b[offFFS1Size:]))
	} else {
		size = le.Uint64(b[offSize:])
	}
	// The division keeps the multiplication in sectors from wrapping around.
	// A negative fs_size is a huge one here, and refused with it.
	if size == 0 || size > partSectors/uint64(fsize/sectorSize) {
		return superblock{}, refuse("inconsistent superblock: %d fragments of %d bytes in a partition of %d sectors", size, fsize, partSectors)
	}
	// fpg is an int32 on disk.
	if fpg == 0 || fpg > 1<<31-1 || uint64(ncg) != (size-1)/uint64(fpg)+1 {
		return superblock{}, refuse("inconsistent superblock: %d fragments in %d groups of %d", size, ncg, fpg)
	}
	return superblock{frags: size, fsize: uint64(fsize), fpg: uint64(fpg), clean: b[offClean] != 0}, nil
}

func powerOfTwo(v, low, high uint32) bool {
	return v >= low && v <= high && v&(v-1) == 0
}
