//go:build !unix

package platform

import "io/fs"

// fileIDs: no owner to keep here.
func fileIDs(fs.FileInfo) (uid, gid int) { return -1, -1 }

// vetOwner: no owner or mode bits to check here.
func vetOwner(fs.FileInfo, string) error { return nil }
