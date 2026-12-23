//go:build !unix

package agent

import "os"

// noFollow is 0 here: there is no O_NOFOLLOW. A link or reparse point is only
// refused by the Lstat in openLog, which a swap between it and the open can
// beat; the descriptor judged after the open describes the link's target.
const noFollow = 0

// vetPlatform: no link count or owner to check here.
func vetPlatform(*os.File, os.FileInfo, string) error { return nil }

// vetDirOwner: no owner or mode bits to check here.
func vetDirOwner(os.FileInfo, string) error { return nil }
