# Changelog

## Unreleased

### Added

- `guest-init disk grow` (OpenBSD): gives the space of a larger virtual disk to
  the MBR partition, the disklabel and the FFS filesystem. It is meant for
  qcow2 images enlarged by the cloud, run from `/etc/rc.securelevel`.
  - It grows **only the partition that ends last** on the disk, never `/`.
  - It does nothing on a RAM disk system (`bsd.rd`), which has no system disk.
  - Disks with a GPT are not supported; beyond 2 TiB an MBR cannot describe
    the disk.
  - Untested: see [Growing the disk](README.md#growing-the-disk-openbsd).
