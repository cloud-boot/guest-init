//go:build !unix

package agent

// noFollow is 0 here: there is no O_NOFOLLOW. A link or reparse point is
// refused by the Lstat in openLog (a symbolic link or junction is not a regular
// file) and the descriptor is judged after the open.
const noFollow = 0
