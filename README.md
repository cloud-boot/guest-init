<p align="center"><img src="https://raw.githubusercontent.com/cloud-boot/brand/main/social/cloud-boot.png" alt="cloud-boot" width="480"></p>

# cloud-boot/guest-init

An OS-agnostic first-boot agent for cloud guests, written in pure Go to replace
cloud-init on OpenBSD, Windows, Alpine Linux and Ubuntu alike. One static binary
(`CGO_ENABLED=0`), no Python, no shell interpolation.

That is the goal; support is not equal yet. Today, on OpenStack:

| System       | Status    | What the code does today |
|--------------|-----------|--------------------------|
| OpenBSD      | supported | all the steps below, [disk growth](#growing-the-disk-openbsd) of the last partition, an `rc.d` script, tests on a real OpenBSD 7.9 VM in CI |
| Ubuntu       | partial   | hostname, host keys, `authorized_keys`, user data; **no `sshd` restart** (the step fails at every boot and `sshd` is not told about the new keys), no systemd unit, default user `root`; unit tests run on `ubuntu-latest`, no boot test |
| Alpine Linux | partial   | the same Linux code as Ubuntu; **no `sshd` restart**, no OpenRC script, no CI lane on Alpine, not tested |
| Windows      | targeted  | builds, unit tests run on `windows-latest`; hostname, `authorized_keys` and `sshd` restart are not implemented (see [Platforms](#platforms)) |

Network configuration beyond the system's own DHCP, user creation and package
installation are not implemented on any system.

```
guest-init run [flags]     read the datasource, apply it once per instance
guest-init disk grow       grow the last partition to a larger disk (OpenBSD)
guest-init version
```

## What it does

1. Reads instance data from a **datasource**: the OpenStack config drive
   (label `config-2`) first, then the metadata service
   (`http://169.254.169.254`).
2. Applies it, once per instance id (marker under `--state-dir`, default
   `/var/lib/guest-init`):
   - sets the hostname (OpenBSD: `/etc/myname` and the live hostname);
   - installs `public_keys` in the login user's `authorized_keys`;
   - regenerates the SSH host keys, restarts `sshd` (OpenBSD only), and prints
     the public keys to the console (see below);
   - runs a `#!` user-data script;
   - or applies a `#guest-init` HCL2 document (`#cloud-config` is refused).

Two kinds of step, each with its own marker under
`<state-dir>/<instance-id>/`:

- **Idempotent steps** (hostname, host keys, `authorized_keys`, and the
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
goes to the user it names. The user must already exist: guest-init does not
create users (see the roadmap).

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
  `openstack/latest/user_data`.
- **Metadata service**: `GET /openstack/latest/meta_data.json` and `user_data`
  with `--request-timeout`, `--retries`, no redirects, and a size cap.
- **Instance id**: `meta_data.json` `uuid`, which Nova sets from
  `instance.uuid` in `InstanceMetadata._metadata_as_json`
  (`nova/api/metadata/base.py`). The id is validated (no separators, no `..`)
  because it names a marker file.

The `Datasource` interface is small; EC2 and NoCloud are follow-ups.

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
ssh_authorized_keys = [..] }`, `file "ABSOLUTE-PATH" { content, permissions }`,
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
    (`~`, `~/.ssh`, `~/.ssh/authorized_keys`) may be a symlink, or the user is
    refused; a missing home directory is created owned by the user, mode 0755.
    The home is then opened as its own `os.Root` and the `.ssh` mkdir, read,
    write and chown all go through it, so a process of that user swapping
    `~/.ssh` for a link to another directory cannot redirect them.
  - `file` blocks (and every other path): the final component may not be a
    symlink; intermediate symlinks are followed as long as they stay inside
    `--root`. That is not a privilege boundary: user data can already run any
    command as root, so `file` has the same authority as `run`.
- Evaluating a document is bounded, because it is not covered by that
  argument: a `run` bomb comes after the host keys and the authorized keys and
  runs once, but the document is evaluated first, at every boot. Each `Parse`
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
- Metadata values are never interpolated into a shell command; hostnames and
  user names are validated.
- Parsers are fuzzed (`FuzzParse`, `FuzzParseMeta`,
  `FuzzOpenImage`, `FuzzParseMounts`, `FuzzParseDisklabel`) with the corpus
  committed under `testdata/fuzz`. CI runs
  `govulncheck`, `go test -race` and a cross-build matrix.
- `--root DIR` (anything but `/`) makes a dry run: files are written under DIR
  and no command is executed.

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

## Growing the disk (OpenBSD)

An installed image (qcow2) booted on a larger virtual disk keeps its old size.
The command is meant for such images, enlarged by the cloud when an instance is
created or resized. A RAM disk system (`bsd.rd`) has no system disk: there it
does nothing.

`guest-init disk grow` gives the space to **the partition that ends last, and
only to that one**: it enlarges the OpenBSD MBR partition and the disklabel,
then the filesystem with growfs(8). With the automatic layout of an obimage
image that partition is `/home`. **`/` does not grow** when swap or another
partition follows it, and it never grows even when it is last: growfs(8) needs
the filesystem unmounted.

Call it from `/etc/rc.securelevel`, which `/etc/rc` runs after the filesystems
are mounted and before the securelevel is raised. guest-init does not edit any
`rc` file; create the file if it does not exist:

```sh
# /etc/rc.securelevel
/usr/local/sbin/guest-init disk grow
```

One log line says what happened. Nothing is changed, and the exit status is 0,
when there is less than 64 MiB to gain, when the last partition is swap, `/`, not
a mounted 4.2BSD filesystem or busy, when the disk is GPT, when `/` is a RAM disk
(`bsd.rd`), or when anything read is not what was expected. Data volumes are
never picked: the disk is the one that holds `/`, unless `--disk` names another.

The steps are: unmount, `fsck_ffs -p`, write the MBR entry and the label (no
start offset and no byte of boot code changes), `disklabel -c`, `growfs`,
`fsck_ffs -p`, mount with the same options. A failure after the unmount still
tries to mount, prints `DISK GROW FAILED` and exits with status 1; `/etc/rc`
goes on booting. Nothing is ever shrunk or created anew.

There is no once-per-instance marker: the 64 MiB threshold makes the next boot a
no-op, and a later enlargement of the disk is taken too.

Whether there is something to do is read from the FFS superblock, not from the
label, so a run that stopped after writing the label is finished by the next one.
growfs(8) on OpenBSD grows to a whole number of cylinder groups only, so up to one
group at the end of the partition stays unused.

When the partition is neither mounted nor clean, which an interrupted growfs(8)
can leave behind, nothing is changed, `DISK GROW FAILED` is printed with the exit
status 1 and the commands to run by hand. An interruption in the middle of
growfs(8) itself is not tested: if the boot-time fsck repairs and mounts such a
filesystem and its superblock already has the new size, later runs see nothing to
grow.

An MBR cannot describe more than 2 TiB: on a larger disk the growth stops there
and the log says so. Only 512-byte sectors are supported.

What was run: the CI test grows a `vnd(4)` disk; by hand, an OpenBSD 8.0/amd64
qcow2 image with the automatic layout was enlarged from 20 to 24 GiB under
QEMU, and `/etc/rc.securelevel` grew `/home` at boot (securelevel 0), keeping a
100 MB file intact. The next boot changed nothing, and `fsck_ffs -f -n` then
found every filesystem clean.

**Untested**: a resize by a real cloud hypervisor, a `growfs` interrupted
midway, and a disk of more than 2 TiB on a real kernel.

The superblock parser and the parsers of mount(8) and disklabel(8) output are
fuzzed.

`--disk sd0` names the disk. `--root DIR` (other than `/`) is a dry run on the
image `DIR/dev/r<disk>c`: `--disk` is required, nothing is written and no program
runs.

## Flags (`run`)

`--root` (default `/`), `--user`, `--datasource`, `--metadata-url`,
`--config-drive-dir`, `--config-drive-dev`, `--state-dir`, `--console`,
`--request-timeout`, `--retries`, `--exec-timeout`.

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

Not in v0: disk growth on GPT disks, of `/`, or on other systems than OpenBSD,
data volumes, network configuration beyond DHCP, EC2 and NoCloud
datasources, `vendor_data`, the missing Linux pieces (`sshd` restart, service
files), the Windows implementation, user creation.

## Development

```
task test race vet fuzz openbsd
```

Licence: see `LICENSE`.
