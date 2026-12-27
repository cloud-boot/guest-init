package platform

import (
	"context"
	"io/fs"
)

// Files are the confined file operations a user operation needs; a
// *confine.Root has them. An interface, as confine imports this package.
type Files interface {
	ReadFile(p string, max int64) ([]byte, error)
	WriteFile(p string, data []byte, perm fs.FileMode) error
	MkdirAll(p string, perm fs.FileMode) error
	Lstat(p string) (fs.FileInfo, error)
	Chown(p string, uid, gid int) error
	Replace(oldp, newp string) error
	Remove(p string) error
	Abs(p string) (string, error)
}

// Account is a login account a #guest-init document asks to have. It never
// carries a password: the account is locked for password login.
type Account struct {
	Name string
	// Groups are secondary groups, which must already exist.
	Groups []string
	// Shell is the login shell, "" for the system's default.
	Shell string
}

// Host is what a user operation acts through.
type Host struct {
	// Root confines every file read and written.
	Root Files
	// Run executes a program with an argv, never through a shell.
	Run func(ctx context.Context, name string, args ...string) error
	// Live is false under --root DIR: Run then executes nothing, so what a
	// program would have done cannot be verified afterwards.
	Live bool
	Logf func(format string, args ...any)
}

// UserOps are the per-OS account operations. A platform without them has a nil
// Platform.Users, and the agent refuses with ErrUnsupported.
type UserOps struct {
	// Ensure creates the account, or completes the secondary groups of one
	// that exists. It never changes the uid, home, shell or password of an
	// existing account.
	Ensure func(ctx context.Context, h Host, a Account) error
	// Doas makes the managed rules grant exactly names root without a
	// password; no name removes them.
	Doas func(ctx context.Context, h Host, names []string) error
}
