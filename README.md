<p align="center"><img src="https://raw.githubusercontent.com/cloud-boot/brand/main/social/cloud-boot.png" alt="cloud-boot" width="480"></p>

# cloud-boot/guest-init

An OS-agnostic first-boot agent for cloud guests, written in pure Go to replace
cloud-init on OpenBSD, Windows, Alpine Linux and Ubuntu alike. One static binary
(`CGO_ENABLED=0`), no Python, no shell interpolation.

That is the goal; support is not equal yet. Today, on OpenStack:

| System       | Status    | What the code does today |
|--------------|-----------|--------------------------|
| OpenBSD      | supported | all the steps below including [user creation](#creating-a-user), an `rc.d` script, tests on a real OpenBSD 7.9 VM in CI |
| Ubuntu       | partial   | hostname, host keys, `authorized_keys`, user data; **no `sshd` restart** (the step fails at every boot and `sshd` is not told about the new keys), no systemd unit, default user `root`; unit tests run on `ubuntu-latest`, no boot test |
| Alpine Linux | partial   | the same Linux code as Ubuntu; **no `sshd` restart**, no OpenRC script, no CI lane on Alpine, not tested |
| Windows      | targeted  | builds, unit tests run on `windows-latest`; hostname, `authorized_keys` and `sshd` restart are not implemented (see [Platforms](#platforms)) |

[Static networking](#static-networking-openbsd) from `network_data.json` and
user creation are implemented on OpenBSD only; elsewhere a document that asks
for a user gets `not supported on this OS`. Package installation is not
implemented on any system.

```
guest-init run [flags]     read the datasource, apply it once per instance
guest-init version
```

## What it does

1. Reads instance data from a **datasource**: the OpenStack config drive
   (label `config-2`) first, then the metadata service
   (`http://169.254.169.254`).
2. Applies it, once per instance id (marker under `--state-dir`, default
   `/var/lib/guest-init`):
   - first, configures the [network](#static-networking-openbsd) (OpenBSD only);
   - sets the hostname (OpenBSD: `/etc/myname` and the live hostname);
   - creates the users a document asks for, before their keys and before its
     files and commands;
   - installs `public_keys` in the login user's `authorized_keys`;
   - regenerates the SSH host keys, restarts `sshd` (OpenBSD only), and prints
     the public keys to the console (see below);
   - runs a `#!` user-data script;
   - or applies a `#guest-init` HCL2 document (`#cloud-config` is refused).

Two kinds of step, each with its own marker under
`<state-dir>/<instance-id>/`:

- **Idempotent steps** (hostname, users, host keys, `authorized_keys`, and the
  announcement of the host keys with the `sshd` restart): the marker is written
  after the step succeeded; a failed step is retried at the next boot. The host
  keys are generated once: a failed announcement or `sshd` restart is retried
  alone and never regenerates the keys.
- **User code** (a `#!` script, the `file` blocks and `run` commands of a
  `#guest-init` document): the marker is written **before** the step runs, as cloud-init
  does (`FileSemaphores._acquire` in
  [cloudinit/helpers.py](https://github.com/canonical/cloud-init/blob/main/cloudinit/helpers.py)),
  and the step is never replayed. A script that reboots the machine
  (`syspatch; reboot`) therefore runs once, and a `run` command that fails after an
  earlier one created a user does not repeat it. A failure is reported at that
  boot and recorded in `<action>.failed` next to the marker; later boots log it
  without running anything.

A new instance id (a clone of the image) runs everything again.

## Login user

The login user is explicit.

| Platform | Default `--user` |
|----------|------------------|
| OpenBSD  | `openbsd`        |
| others   | `root`           |

Override with `--user NAME`. `meta_data.json` `public_keys` go to that user's
`~/.ssh/authorized_keys`. A `user` block's `ssh_authorized_keys`
goes to the user it names. That user must already exist, unless its block says
`create = true`: a misspelled name fails instead of creating an account.

### Creating a user

```hcl
#guest-init
user "alice" {
  create              = true
  groups              = ["wheel"]     # must exist
  shell               = "/bin/ksh"    # must be listed in /etc/shells
  doas                = "nopass"      # or "none", the default
  ssh_authorized_keys = ["ssh-ed25519 AAAA... me@laptop"]
}
```

`groups`, `shell` and `doas` are refused without `create = true`. There is no
password attribute: the account is created with 13 asterisks in
[master.passwd(5)](https://man.openbsd.org/master.passwd.5) and is reached by
key. On OpenBSD:

- [useradd(8)](https://man.openbsd.org/useradd.8) is run with an argv, after
  guest-init has checked what it does not: a missing group is only a warning
  there and the shell is not looked at. Names are at most 31 characters,
  secondary groups at most 14.
- An account that already exists keeps its uid, home, shell and password; only
  the missing secondary groups are added. No group is ever removed. An account
  with uid 0 is refused. The adoption is logged.
- `useradd`, `usermod` and `doas` are run from `/usr/sbin` and `/usr/bin`,
  whatever `PATH` says.
- **`create = true` also acts on an account that already exists, system
  accounts included.** The groups listed are added to it,
  `doas = "nopass"` gives it root without a password, and the keys of the block
  are installed for it when its home is its own (see [Security](#security)).
  Only uid 0 is refused: check the name. No rule is
  written for an account whose block does not say `doas = "nopass"`, but a group
  such as `wheel` can carry rights under your own doas.conf.
- A group bearing the new user's name, with no such user, is refused. A
  `useradd` that failed half way may leave one behind: remove it before the
  next boot.
- `doas = "nopass"` puts `permit nopass "alice"` in one block of
  [/etc/doas.conf](https://man.openbsd.org/doas.conf.5) delimited by
  `# BEGIN guest-init` and `# END guest-init`, at the end of the file. Every
  other line is kept. The last matching rule wins, so **this block overrides an
  earlier `deny` for the same user**. The new file is root:wheel 0600, checked
  with `doas -C` before it replaces the old one; a file writable by group or
  others, or owned by someone else, is not rewritten. Nor is one whose markers
  were edited by hand (blanks at the end of a marker apart): restore them or
  remove the block.
- The block is rewritten only when a document creates a user: it then holds
  exactly the users that ask for `nopass`.
- Removing a `user` block takes effect at the next instance id only, and removes
  nothing but the `doas` rule: the account and its keys stay. If the new
  document creates no user at all, the managed block is not rewritten, so its
  `nopass` rules stay too.
- Under `--root DIR` no command runs, so no account is created and the keys of
  an account that would have been are not installed.
- The step is retried at the next boot until it succeeds. The `file` and `run`
  blocks run once, at the first boot, even if a user could not be created.

Note: `openbsd` as the OpenBSD default is a convention chosen here, to be
confirmed against the account that `tools/obimage` creates; pass `--user` if
your image differs.

## Host keys on the console

After regenerating the host keys, guest-init prints the public keys to the
console, so that a client can pin them before the first connection
(`osvm hostkeys`, fleettools#433):

```
guest-init:  ssh-ed25519 SHA256:3b0Hn...
guest-init:  ssh-rsa SHA256:Qm7k...
-----BEGIN SSH HOST KEY KEYS-----
ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA... root@host
ssh-rsa AAAAB3NzaC1yc2EAAAADAQAB... root@host
-----END SSH HOST KEY KEYS-----
```

Only `type base64 [comment]` lines are inside the block; the SHA256
fingerprints (unpadded base64, as in `ssh-keygen -l`) are printed before it,
with a log prefix. Nothing is printed between the markers but keys.
`--console /dev/console` also writes the announcement to that file.

## Datasources

`--datasource auto` (default) tries the config drive, then the metadata
service. `configdrive` and `metadata` force one.

- **Config drive**: a block device labelled `config-2` (Nova
  `config_drive_format`: `iso9660`, the default, or `vfat`), read in pure Go
  with [go-filesystems](https://github.com/go-filesystems) iso9660 (Rock Ridge
  and Joliet) and fat32. No mount is needed. `--config-drive-dev PATH`
  (repeatable) names devices to probe; `--config-drive-dir DIR` reads an
  already mounted drive. Layout: `openstack/latest/meta_data.json`,
  `openstack/latest/user_data`, `openstack/latest/network_data.json`.
- **Metadata service**: `GET /openstack/latest/meta_data.json`, `user_data` and
  `network_data.json`, with `--request-timeout`, `--retries`, no redirects, and a size cap.
- **Instance id**: `meta_data.json` `uuid`, which Nova sets from
  `instance.uuid` in `InstanceMetadata._metadata_as_json`
  (`nova/api/metadata/base.py`). The id is validated (no separators, no `..`)
  because it names a marker file.

The `Datasource` interface is small; EC2 and NoCloud are follow-ups.

## Static networking (OpenBSD)

With `--network auto` (the default), guest-init turns Nova's
`network_data.json` into the files OpenBSD reads itself at boot:
`/etc/hostname.<if>`, `/etc/mygate` and the `nameserver` lines of
`/etc/resolv.conf`. It handles static IPv4 and IPv6 addresses, DHCP and SLAAC,
MTU, extra routes and VLANs. `--network off` disables the step.

Only OpenBSD applies it. Other systems still read and check the document, and
change nothing: a document that cannot be read or fetched, or that the parser
refuses (a bond, for one), is logged and the step succeeds; one with static
addresses logs that this is not supported.

- Only OpenBSD 7.9 and 8.0, whose kernel structures are checked. On any other
  release nothing is written or changed, and the other steps run.
  - A document that only asks for DHCP or SLAAC logs a line naming the release;
    the step succeeds and is done.
  - One that also gives an MTU or DNS servers logs a warning naming them. This is
    no failure, but the step is not done: they are applied at the first boot on a
    supported release.
  - One with static addresses, routes or VLANs makes the step fail, and is
    applied once the system runs a supported release.
- A subnet without DHCP needs the **config drive**: the metadata service is not
  reachable before the network is up.
- It runs once per instance id. An instance that an older guest-init already set
  up is left alone on upgrade.
- When the files already describe the document (the usual DHCP image), nothing
  is written and nothing is run.
- The whole document is checked first. A MAC address that matches no interface,
  or several, or an existing `/etc/hostname.<lladdr>` for one of them, refuses
  everything. Interfaces the document does not name are left alone.
- The running system is configured by asking the kernel directly (ioctls and
  the routing socket); `ifconfig`, `route` and `netstart` are not run. Where
  autoconfiguration is turned off, the step first waits (30 s at most) for
  `dhcpleased` or `slaacd` to withdraw its address, then adds the static ones.
- Addresses, autoconfiguration flags and routes are then verified, and watched
  for a few seconds. On failure the previous files and the previous running
  state are put back. Backups of the replaced files stay in
  `<state-dir>/<instance-id>/network.backup/`. A failure does not stop the other
  steps and is retried at the next boot.
- `/etc/hostname.<if>` of a named interface is rewritten whole: lines written by
  hand are dropped. An address set by hand stays on the running interface and is
  gone at the next reboot.
- The read-back after a restore does not compare multicast or non-static routes,
  or leases, and does not await IPv6 duplicate address detection.
- A restore removes every IPv6 link-local address that was not there before,
  including one added by hand while the step was running.
- File contents are printed again from parsed values; no string of the document
  is copied, because netstart evaluates these files as root.

Limits:

- bonds are refused;
- no DHCPv6 client: `ipv6_dhcp` and `dhcpv6-stateful` networks get
  `inet6 autoconf` and a warning;
- one default route per family (the first); OpenBSD ignores `/etc/mygate` for a
  family that also uses autoconfiguration;
- a gateway must be inside its network's prefix, or IPv6 link-local: a `/32`
  address with an off-link gateway is refused;
- static routes of DHCP and SLAAC networks are ignored;
- a static IPv6 link-local address is refused: the kernel assigns it;
- an IPv6 link-local DNS server is left out with a warning (it needs an
  interface), and the rest of the document is applied, even if no DNS server
  remains. At most 16 are named; if there are more, one further warning says so;
- a link-local address whose bytes 2-3 are not zero is refused (the kernel
  keeps the interface index there).

## The `#guest-init` document (HCL2)

User data whose first line is `#guest-init` is an
[HCL2](https://github.com/hashicorp/hcl/blob/main/hclsyntax/spec.md) document,
parsed **strictly**: an unknown attribute or block, a repeated one, a syntax
error or an invalid value refuses the whole document (nothing is applied), with
`user-data:LINE:COL` where the parser knows it. Sizes are capped (input 65535
bytes, 64 files of at most 1 MiB each, 256 commands of at most 1024 arguments,
32 users, 64 keys per user). **`#cloud-config` is refused** with an error that
points here: the YAML format is not supported.

```hcl
#guest-init
locals {
  site = "paris"
}

hostname = "web-${local.site}-${instance.id}"

user "openbsd" {
  ssh_authorized_keys = [
    "ssh-ed25519 AAAA... me@laptop",
  ]
}

file "/etc/motd" {
  content     = "hello from ${instance.hostname}\n"
  permissions = "0644"          # octal, at most 0777; default 0644
}

file "/etc/blob" {
  content = base64decode("aGVsbG8=")   # replaces cloud-config `encoding: b64`
}

run = [
  ["ls", "-l", "/"],            # argv, no shell
  ["sh", "-c", "echo done"],    # ask for a shell explicitly
]
```

Schema: `hostname` (string), `locals { NAME = expr }`, `user "NAME" {
ssh_authorized_keys = [..], create, groups = [..], shell, doas }` (see
[Creating a user](#creating-a-user)), `file "ABSOLUTE-PATH" { content, permissions }`,
and `run`, a list of argv lists. `run` entries are never passed to a shell.
Paths must be absolute, without `..` or NUL; the size cap on `content` applies
after evaluation.

Variables: `instance.id`, `instance.name`, `instance.hostname`,
`instance.availability_zone`, `instance.project_id` (strings, `""` when the
datasource did not provide them), `meta` (map of strings, the instance user
metadata; empty when none), `os` (`runtime.GOOS`) and `local.NAME` (or
`local["NAME"]`). Locals may refer to each other in any order; a cycle, a
duplicate or an unknown local is an error. A missing value is empty, never
unknown. Literal `${` and `%{` are written `$${` and `%%{`; heredocs (`<<EOT`,
`<<-EOT`) and template directives (`%{ if }`, `%{ for }`) work.

Functions: a fixed, pure table; the output depends only on the document and
the instance data. The Terraform-compatible string, numeric, collection and
encoding set (`format`, `join`, `split`, `replace`, `regex`, `lower`, `upper`,
`trimspace`, `substr`, `length`, `lookup`, `merge`, `concat`, `keys`,
`jsonencode`, `jsondecode`, `formatdate`, `timeadd`, `range`, `parseint`, `min`,
`max`, ...) plus `base64encode`, `base64decode`, `cidrhost`, `cidrnetmask` and
`cidrsubnet`. There is **no** `env`, `file`, `templatefile`, `timestamp` or
`uuid` (they fail as unknown functions): the document cannot read the host and
cannot differ between two evaluations.

User data starting with `#!` is written to the state directory and executed
(with `--exec-timeout`). Anything else is ignored: one log line, recorded once
per instance (`user-data-unsupported`), not an error at every boot.

Everything a child program prints is prefixed with `guest-init: [<program>] `
on every line (a lone carriage return also starts a new prefixed line), so a
script cannot print a line that starts with `-----BEGIN SSH HOST KEY KEYS-----`
through guest-init. User data runs as root: it could still open `/dev/console`
itself, so the block vouches for the keys guest-init generated only as far as
the user data is trusted.

A program's output goes to an append-only file, `/var/log/guest-init/<program>.log`
(mode 0600), not to a pipe; what it wrote during the run is printed (prefixed)
when it exits. So guest-init never waits for a daemon the program started in
the background, and that daemon is never killed by a broken pipe: what it
prints later goes on landing in the log file.

The log directory is opened once (`os.Root`) and checked: a symbolic link or a
non-directory is refused, and on unix so is one not owned by the effective user
or writable by its group or others (guest-init does not repair someone else's
directory; one it creates is 0700). The rotation and the open then go through
that open directory, not through its path, so someone who can write in the
parent (Ubuntu's `/var/log` is `root:syslog` 0775) and replaces the directory
after the check redirects nothing. A log file that is a symbolic link is refused,
including one swapped in just before the open (the name is compared with the
file that was opened). On unix the open also uses `O_NONBLOCK|O_NOCTTY` and a
file with more than one link is refused; anything that is not a regular file is
refused (judged on the open descriptor), and the file is forced to mode 0600 and
to the effective user's ownership.

When a log is larger than 4 MiB at the start of a run it is renamed to
`<program>.log.0`, replacing the previous one, and a fresh file is opened. The
bound is checked only then: a program's logs stay near 8 MiB plus what one run
writes, but a background process the program left behind keeps its descriptor,
goes on writing to the rotated file (`.log.0`) after a rotation, and is not
bounded by it.

## Security

- Every fetch and file read has a size cap; redirects are refused.
- Every write goes through an `os.Root` confined under `--root`: absolute,
  cleaned paths only, `..` and symlink escapes are refused, targets that are
  symlinks or directories are refused, writes are atomic. Under `--root /` the
  root is the whole system, so "inside the root" is no protection against a
  symlink that points elsewhere in it. What is guaranteed there:
  - `authorized_keys`: no component from the user's home directory down
    (`~`, `~/.ssh`, `~/.ssh/authorized_keys`) may be a symlink. Run as root,
    the home and `.ssh` must belong to the account (an empty `.ssh` of root is
    taken over), and `authorized_keys` must be a regular file of the account
    with a single link; otherwise the user is refused. So an account
    whose home is another's, such as `daemon` with `/root` on OpenBSD, gets no
    keys. A missing home is created, owned by the user and 0755, only when
    every directory above it belongs to root and is not writable by others.
    Owner and mode are set on the open descriptor, before the file takes its
    name: nothing is chowned or chmodded by path.
  - `file` blocks (`write_files`): the final component may not be a symlink.
    The path is walked one component at a time. A parent symlink is followed,
    if it stays inside `--root`, only while every directory passed so far,
    including those the previous links led through, is one root alone can
    write; from the first directory someone else can write,
    a parent that is a symlink is refused. More than 32 links are refused.
  - Other paths are fixed system paths.
- Evaluating a document is bounded, because it is not covered by that
  argument: a `run` bomb comes after the host keys and the authorized keys and
  runs once, but the document is evaluated before them: at the first boot, and
  at later boots while the hostname, users, authorized keys or config step is
  not done. Each `Parse`
  has one evaluation budget of 16 MiB: every value evaluation produces (a
  template part, a local, a collection element, a function result, one
  iteration of a `for`) is charged its size plus 256 bytes, and past the total
  the document is refused. One value (a local, a function result) is capped at
  2 MiB. Before they allocate, `format` and `formatlist` refuse any width or
  precision above 4096 and are charged from their arguments, `setproduct`
  refuses more than 4096 elements, and `replace`, `regex_replace`, `indent`
  and `join` are charged from their arguments. Unused locals count too. The
  arguments of every function call and operator are charged before the call.
  Numbers are arbitrary precision (`1e30000000` is a 10-byte literal that
  prints 30 million digits): one beyond the float64 range (binary exponent
  above 1100 or below -1100) is refused, as a literal, an argument or a
  result, and a number is charged for the digits it prints. `regex`,
  `regexall` and `regex_replace` refuse a pattern over 512 bytes or a subject
  over 64 KiB, and the sum of pattern length x subject length over all calls
  is capped at 2^26.
- The budget cannot meter a library call that does unbounded work before it
  has a result, so the evaluation runs in a child process (the agent's own
  binary, hidden `config-eval` subcommand: the document on stdin, the evaluated
  result as JSON on stdout) under RLIMIT_CPU (5 s, hard limit 6 s),
  RLIMIT_DATA (512 MiB; darwin does not enforce it), a 256 MiB soft memory
  limit, an empty environment (on FreeBSD, where the agent only builds for
  development, and on Windows, a targeted system where it is not yet usable,
  the child runs without the two rlimits: the soft memory limit and the wall
  timeout are its only bounds) and a wall timeout of 8 s, after which it is
  killed by PID. The parent reads at most 48 MiB from it and validates the
  result again as it validated the document. A child that crashes, hangs, is
  killed or writes garbage is an ordinary refusal. A document that fails to
  evaluate costs the `config` step alone: it is recorded in `config.failed`
  and `config.evalfailed` BEFORE the metadata steps run (a kill of the agent
  during them cannot make the next boot evaluate the document again), the
  hostname, host keys and authorized keys from the metadata are still applied,
  and a later boot does not evaluate the document again. A `run` command that
  fails writes `config.failed` only: the document stays evaluable, so a
  hostname or key step retried at the next boot still sees it. A document the
  evaluator refuses (invalid, over a limit) is final at once. A failure that
  may be transient (the child cannot start, times out, is killed or writes
  garbage) is retried once in the same boot before it is recorded, so the
  evaluation adds at most 2 x (8 s + 1 s pipe grace) = 18 s to a boot.
  CI runs the tests on a real OpenBSD 7.9 VM (`openbsd` job), where
  RLIMIT_DATA counts anonymous mappings.
- A created account has no usable password. `doas = "nopass"` gives it root:
  whoever writes the user data already runs commands as root.
- Metadata values are never interpolated into a shell command; hostnames and
  user names are validated.
- Parsers are fuzzed (`FuzzParse`, `FuzzParseMeta`,
  `FuzzOpenImage`, `FuzzStripDoasBlock`, `FuzzRender`) with the corpus committed under `testdata/fuzz`. CI runs
  `govulncheck`, `go test -race` and a cross-build matrix.
- `--root DIR` (anything but `/`) makes a dry run: files are written under DIR
  and no command is executed.

## Tried on OpenStack

guest-init v0.3.0 was tried on an OpenStack cloud (Nova with KVM) with OpenBSD
8.0 amd64 (GENERIC.MP).

With what the cloud itself provided:

- DHCP, with the metadata service;
- the config drive, presented as a CD (`cd0`);
- a second network interface;
- the same state after a reboot.

With a hand-written config-drive document, not one Nova produced:

- a static address, a route, an MTU and `--network off`;
- a VLAN interface: configuration only, no traffic went over it;
- a failed change rolled back, then retried;
- a gateway outside its network's prefix refused.

A local KVM stand-in also covered VLAN, MTU, rollback and `--network off`, and
is the only place where static addresses were mixed with SLAAC.

Not tested: a real static subnet without DHCP, IPv6 or SLAAC on a cloud, SSH
login, Linux or Windows instances.

### Disk bus for OpenBSD images

Set the image properties `hw_scsi_model=virtio-scsi` and `hw_disk_bus=scsi`.
With them, OpenBSD sees the full UUID of an attached volume as its disk serial;
with virtio-blk it sees no serial. With virtio-blk and a volume attached at
creation, the first boot hung after `softraid0` in 2 of 2 tries, and a hard
reboot booted. The cause is unknown; the hang happens before guest-init runs.

## Install on OpenBSD

```
CGO_ENABLED=0 GOOS=openbsd GOARCH=amd64 go build -trimpath -o guest-init ./cmd/guest-init
install -m 0555 guest-init /usr/local/sbin/guest-init
install -m 0555 rc.d/guest_init /etc/rc.d/guest_init
rcctl enable guest_init
```

Caveat: `/etc/rc` runs `ssh-keygen -A` and starts `sshd` before the rc.d
scripts, so the keys baked into the image are live for a moment. guest-init
regenerates them and restarts `sshd`; do not trust a host key printed before
the `-----BEGIN SSH HOST KEY KEYS-----` block of the same boot.

The script waits for guest-init in the foreground, so that later `rc.d` scripts
see the keys it installed. rc.subr(8) bounds `start` by `daemon_timeout`
(default 30 s) and kills the started process with SIGALRM when it is exceeded;
a user-data script can run longer, so the script sets `daemon_timeout=3600`
before sourcing `rc.subr`, the place rc.subr(8) names for service-specific
defaults (override with `guest_init_timeout` in `rc.conf.local`). Running it
from `rc.firsttime` was not chosen: that file is run once per installation, not
once per instance id.

### Baking it into an obimage image

`tools/obimage` (in mesocentre-deploy) builds the OpenBSD image. In its image
recipe, copy the binary to `/usr/local/sbin/guest-init`, the script to
`/etc/rc.d/guest_init`, and add `guest_init` to `pkg_scripts` in
`/etc/rc.conf.local` (this is what `rcctl enable guest_init` does). Remove
`/etc/ssh/ssh_host_*` and `/var/lib/guest-init` from the image so every
instance generates its own keys and runs once.

## Flags (`run`)

`--root` (default `/`), `--user`, `--datasource`, `--metadata-url`,
`--config-drive-dir`, `--config-drive-dev`, `--state-dir`, `--console`,
`--request-timeout`, `--retries`, `--exec-timeout`, `--network` (`auto` or
`off`).

## Platforms

See the support table at the top. Linux and macOS build and are tested in CI
(macOS is a development platform, not a guest target). Windows builds
(`GOOS=windows`) and its unit tests run on `windows-latest`, but no Windows
feature exists yet. What happens today on Windows:

- The portable steps run: datasources (no config-drive device is probed by
  default), the hostname file, and host-key handling through `ssh-keygen` if it
  is on `PATH`.
- Only the live-mode hostname syscall (`SetHostname`) and the sshd restart
  (`RestartSSHD`) return `platform: not supported on this OS`.
- `confine.Chown` returns an error wrapping the same `ErrUnsupported`.
- User lookup reads `/etc/passwd` inside the root: it reports "not found" (or
  the read error) rather than `ErrUnsupported`. There is no rc.d handling.
- Unix mode bits are not enforced; the tests that assert them are skipped on
  Windows until the ACL step.

Service and raw-device support are later steps.

## Roadmap

Not in v0: growfs, static networking outside OpenBSD, bonds, EC2 and NoCloud
datasources, `vendor_data`, the missing Linux pieces (`sshd` restart, service
files), the Windows implementation, user creation on Linux and Windows.

## Development

```
task test race vet fuzz openbsd
```

Licence: see `LICENSE`.
