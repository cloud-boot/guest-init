//go:build !unix

package agent

import "os"

// openExtra is 0 here: no extra flag is needed.
const openExtra = 0

// vetPlatform: no link count or owner to check here.
func vetPlatform(*os.File, os.FileInfo, string) error { return nil }

// vetDirOwner: no owner or mode bits to check here.
func vetDirOwner(os.FileInfo, string) error { return nil }

// fileOwner: no uid to read here (and no agent running as uid 0).
var fileOwner = func(os.FileInfo) (int, bool) { return 0, false }

// checkLinks: no link count to read here.
func checkLinks(os.FileInfo, string) error { return nil }
