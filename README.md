<p align="center"><img src="https://raw.githubusercontent.com/cloud-boot/brand/main/social/cloud-boot.png" alt="cloud-boot" width="480"></p>

# cloud-boot/guest-init

A first-boot agent for cloud guests: cloud-init in pure Go. One static binary
(`CGO_ENABLED=0`), no Python, no shell interpolation. OpenBSD on OpenStack
comes first; Linux and FreeBSD follow.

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
   - sets the hostname (OpenBSD: `/etc/myname` and the live hostname);
   - installs `public_keys` in the login user's `authorized_keys`;
   - regenerates the SSH host keys, restarts `sshd`, and prints the public
     keys to the console (see below);
   - runs a `#!` user-data script;
   - or applies a strict `#cloud-config` subset.

A step that fails is retried at the next boot; the marker is written only when
every step succeeded. A new instance id (a clone of the image) runs everything
again.

## Login user

The login user is explicit.

| Platform | Default `--user` |
|----------|------------------|
| OpenBSD  | `openbsd`        |
| others   | `root`           |

Override with `--user NAME`. `meta_data.json` `public_keys` go to that user's
`~/.ssh/authorized_keys`. A cloud-config `users[].ssh_authorized_keys` entry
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

## Cloud-config subset

User data starting with `#cloud-config` is parsed **strictly**: one YAML
document, unknown keys are an error, sizes are capped.

```yaml
#cloud-config
hostname: web1
users:
  - name: openbsd
    ssh_authorized_keys:
      - ssh-ed25519 AAAA... me@laptop
write_files:
  - path: /etc/motd
    content: hello
    permissions: "0644"
    encoding: b64        # optional, text by default
runcmd:
  - [ls, -l, /]          # exec form, no shell
  - echo done            # string form
```

User data starting with `#!` is written to the state directory and executed
(with `--exec-timeout`). Anything else is ignored with a log line.

## Security

- Every fetch and file read has a size cap; redirects are refused.
- Every write goes through an `os.Root` confined under `--root`: absolute,
  cleaned paths only, `..` and symlink escapes are refused, targets that are
  symlinks or directories are refused, writes are atomic.
- Metadata values are never interpolated into a shell command; hostnames and
  user names are validated.
- Parsers are fuzzed (`FuzzParseCloudConfig`, `FuzzParseMeta`,
  `FuzzOpenImage`) with the corpus committed under `testdata/fuzz`. CI runs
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
`--request-timeout`, `--retries`, `--exec-timeout`.

## Roadmap

Not in v0: growfs, network configuration beyond DHCP, EC2 and NoCloud
datasources, `vendor_data`, a Linux implementation (the Linux files compile
but are stubs), user creation, docs-site and landing pages.

## Development

```
task test race vet fuzz openbsd
```

Licence: see `LICENSE`.
