package platform

// The OpenBSD account operations. The file has no build constraint (its name
// ends in neither _openbsd nor a GOOS), so its tests run on every CI system;
// only platform_openbsd.go puts it to use.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
)

// OpenBSDUsers returns the account operations of OpenBSD: useradd(8),
// usermod(8) and doas.conf(5).
func OpenBSDUsers() *UserOps {
	return &UserOps{Ensure: ensureOpenBSD, Doas: doasOpenBSD}
}

const (
	// obsdMaxName is the login name limit of master.passwd(5).
	obsdMaxName = 31
	// obsdMaxGroups is NGROUPS_MAX-2: useradd(8) truncates a longer list with
	// a warning and succeeds.
	obsdMaxGroups = 14
	// lockedPassword is what master.passwd(5) calls conventional for an
	// account reached by key only.
	lockedPassword = "*************"

	doasConf  = "/etc/doas.conf"
	doasNew   = "/etc/doas.conf.guest-init"
	doasBegin = "# BEGIN guest-init: managed block, rewritten at first boot"
	doasEnd   = "# END guest-init"
	maxEtc    = 1 << 20

	// Programs run as root, by absolute path: what PATH holds does not choose.
	useraddBin = "/usr/sbin/useradd"
	usermodBin = "/usr/sbin/usermod"
	doasBin    = "/usr/bin/doas"
)

// geteuid is a seam: giving doas.conf to root only happens as root.
var geteuid = os.Geteuid

type passwdEntry struct {
	uid, gid int
	shell    string
}

// readPasswd finds name in /etc/passwd; nil means it is not there.
func readPasswd(h Host, name string) (*passwdEntry, error) {
	b, err := h.Root.ReadFile("/etc/passwd", maxEtc)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(l, ":")
		if f[0] != name || len(f) < 7 {
			continue
		}
		uid, e1 := strconv.Atoi(f[2])
		gid, e2 := strconv.Atoi(f[3])
		if e1 != nil || e2 != nil {
			return nil, fmt.Errorf("passwd entry of %q is malformed", name)
		}
		return &passwdEntry{uid, gid, f[6]}, nil
	}
	return nil, nil
}

type group struct {
	gid     int
	members []string
}

// readGroups parses /etc/group; a group listed on several lines has the
// members of all of them.
func readGroups(h Host) (map[string]*group, error) {
	b, err := h.Root.ReadFile("/etc/group", maxEtc)
	if err != nil {
		return nil, err
	}
	gs := map[string]*group{}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(l, ":")
		if len(f) != 4 {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		g := gs[f[0]]
		if g == nil {
			g = &group{gid: gid}
			gs[f[0]] = g
		}
		g.members = append(g.members, strings.Split(f[3], ",")...)
	}
	return gs, nil
}

// missingGroups returns the groups of a that the account is not in yet.
func missingGroups(gs map[string]*group, e *passwdEntry, a Account) []string {
	var missing []string
	for _, n := range a.Groups {
		g := gs[n]
		if g == nil || (g.gid != e.gid && !slices.Contains(g.members, a.Name)) {
			missing = append(missing, n)
		}
	}
	return missing
}

// checkShell requires the shell to be listed in /etc/shells and present:
// useradd(8) checks neither.
func checkShell(h Host, shell string) error {
	b, err := h.Root.ReadFile("/etc/shells", maxEtc)
	if err != nil {
		return fmt.Errorf("shell %s: %w", shell, err)
	}
	if !slices.ContainsFunc(strings.Split(string(b), "\n"), func(l string) bool { return strings.TrimSpace(l) == shell }) {
		return fmt.Errorf("shell %s is not listed in /etc/shells", shell)
	}
	fi, err := h.Root.Lstat(shell)
	if err != nil {
		return fmt.Errorf("shell %s: %w", shell, err)
	}
	if fi.IsDir() {
		return fmt.Errorf("shell %s is a directory", shell)
	}
	return nil
}

// ensureOpenBSD checks everything useradd(8) does not, BEFORE calling it: a
// missing secondary group is only a warning there, and the shell is not looked
// at, so afterwards would be too late.
func ensureOpenBSD(ctx context.Context, h Host, a Account) error {
	if len(a.Name) > obsdMaxName {
		return fmt.Errorf("name is longer than %d characters, the OpenBSD limit", obsdMaxName)
	}
	if len(a.Groups) > obsdMaxGroups {
		return fmt.Errorf("more than %d secondary groups, the OpenBSD limit", obsdMaxGroups)
	}
	e, err := readPasswd(h, a.Name)
	if err != nil {
		return err
	}
	gs, err := readGroups(h)
	if err != nil {
		return err
	}
	for _, n := range a.Groups {
		if gs[n] == nil {
			return fmt.Errorf("group %q does not exist", n)
		}
	}
	if a.Shell != "" {
		if err := checkShell(h, a.Shell); err != nil {
			return err
		}
	}
	if e != nil {
		if e.uid == 0 {
			return errors.New("the account has uid 0: it is not changed")
		}
		if a.Shell != "" && a.Shell != e.shell {
			h.Logf("user %s: exists with shell %s, which is kept (%s asked)", a.Name, e.shell, a.Shell)
		}
		// Said even when nothing changes: keys and doas rules of the document
		// now apply to an account guest-init did not make.
		h.Logf("user %s: the account already exists (uid %d): adopted, not created", a.Name, e.uid)
		missing := missingGroups(gs, e, a)
		if len(missing) == 0 {
			return nil
		}
		if err := h.Run(ctx, usermodBin, "-G", strings.Join(missing, ","), "--", a.Name); err != nil {
			return fmt.Errorf("usermod: %w", err)
		}
		return verifyAccount(h, a)
	}
	// useradd(8) would give the user the uid as gid and leave a group of the
	// same name, with another gid, as it is.
	if gs[a.Name] != nil {
		return fmt.Errorf("a group %q exists and the user does not: not creating it", a.Name)
	}
	args := []string{"-m", "-p", lockedPassword}
	if len(a.Groups) > 0 {
		args = append(args, "-G", strings.Join(a.Groups, ","))
	}
	if a.Shell != "" {
		args = append(args, "-s", a.Shell)
	}
	if err := h.Run(ctx, useraddBin, append(args, "--", a.Name)...); err != nil {
		return fmt.Errorf("useradd: %w", err)
	}
	return verifyAccount(h, a)
}

// verifyAccount reads back what the program did: useradd(8) and usermod(8)
// exit 0 after leaving a group out with a warning.
func verifyAccount(h Host, a Account) error {
	if !h.Live {
		return nil
	}
	e, err := readPasswd(h, a.Name)
	if err != nil {
		return err
	}
	if e == nil {
		return errors.New("the account is not in /etc/passwd after creating it")
	}
	gs, err := readGroups(h)
	if err != nil {
		return err
	}
	if missing := missingGroups(gs, e, a); len(missing) > 0 {
		return fmt.Errorf("not in group(s) %s after the change", strings.Join(missing, ", "))
	}
	return nil
}

// editedMarker reports whether the line l was meant as a marker of the block.
func editedMarker(l string) bool {
	s := strings.TrimSpace(l)
	ok := strings.HasPrefix(s, "#")
	// However many # and blanks were typed, between the words too.
	s = strings.Join(strings.Fields(strings.ToLower(strings.TrimLeft(s, "# \t"))), " ")
	return ok && (strings.HasPrefix(s, "begin guest-init") || strings.HasPrefix(s, "end guest-init"))
}

// stripDoasBlock returns conf without the managed block(s). A block that does
// not end, or begins twice, is refused: removing to the end of the file would
// lose rules. A marker edited by hand is refused too, blanks at its end apart:
// taken for an ordinary line, it would leave the rules of the old block in force.
func stripDoasBlock(conf string) (string, error) {
	var out strings.Builder
	in := false
	for i, l := range strings.SplitAfter(conf, "\n") {
		switch m := strings.TrimRight(l, " \t\r\n"); {
		case m == doasBegin:
			if in {
				return "", fmt.Errorf("%s: the guest-init block begins twice", doasConf)
			}
			in = true
			continue
		case m == doasEnd:
			if !in {
				return "", fmt.Errorf("%s: line %d ends a guest-init block that has not begun", doasConf, i+1)
			}
			in = false
			continue
		case editedMarker(m):
			return "", fmt.Errorf("%s: line %d is an edited guest-init marker: restore it as %q or %q, or remove the block", doasConf, i+1, doasBegin, doasEnd)
		}
		if !in {
			out.WriteString(l)
		}
	}
	if in {
		return "", fmt.Errorf("%s: the guest-init block has no end", doasConf)
	}
	return out.String(), nil
}

// doasRules appends the managed block to conf, which holds none. The last
// matching rule of doas.conf(5) wins, so the block goes at the end. Names are
// quoted: a quoted word is never a keyword.
func doasRules(conf string, names []string) string {
	if len(names) == 0 {
		return conf
	}
	if conf != "" && !strings.HasSuffix(conf, "\n") {
		conf += "\n"
	}
	conf += doasBegin + "\n"
	for _, n := range names {
		conf += `permit nopass "` + n + `"` + "\n"
	}
	return conf + doasEnd + "\n"
}

// doasOpenBSD rewrites the managed block of /etc/doas.conf. The new file is
// root's, mode 0600, and is checked by `doas -C` before it replaces the live
// one; every other line is kept.
func doasOpenBSD(ctx context.Context, h Host, names []string) error {
	have := ""
	fi, err := h.Root.Lstat(doasConf)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", doasConf)
		}
		// doas(1) ignores a file others can write; rewriting it would put into
		// force whatever they wrote.
		if err := vetOwner(fi, doasConf); err != nil {
			return err
		}
		b, err := h.Root.ReadFile(doasConf, maxEtc)
		if err != nil {
			return err
		}
		have = string(b)
	}
	kept, err := stripDoasBlock(have)
	if err != nil {
		return err
	}
	names = slices.Sorted(slices.Values(names))
	want := doasRules(kept, names)
	if want == have {
		return nil
	}
	if err := h.Root.WriteFile(doasNew, []byte(want), 0o600); err != nil {
		return err
	}
	// A no-op once the rename has happened.
	defer func() { _ = h.Root.Remove(doasNew) }()
	if geteuid() == 0 {
		if err := h.Root.Chown(doasNew, 0, 0); err != nil {
			return err
		}
	}
	abs, err := h.Root.Abs(doasNew)
	if err != nil {
		return err
	}
	if err := h.Run(ctx, doasBin, "-C", abs); err != nil {
		return fmt.Errorf("doas -C refuses the new %s, which is left as it was: %w", doasConf, err)
	}
	return h.Root.Replace(doasNew, doasConf)
}
