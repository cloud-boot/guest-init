//go:build !unix

package platform

import "io/fs"

// vetOwner: no owner or mode bits to check here.
func vetOwner(fs.FileInfo, string) error { return nil }
