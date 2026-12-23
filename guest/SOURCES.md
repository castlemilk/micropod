# Where the source of the Linux side is

Micropod's app carries a small Linux machine with programs under the GPL, LGPL and MPL. Those
licences give anyone who gets the programs a right to their source. This file names the exact
source of each one, as found inside Micropod v0.24.19. The licence texts are in
[`NOTICE`](NOTICE).

Releases built with [`sources.lock.json`](sources.lock.json) carry the source itself, in the
`micropod-source-*.tar` files beside the app on the
[release page](https://github.com/castlemilk/micropod/releases). v0.24.19 and older releases don't.
This file is a list of sources. It isn't a written offer to supply them.

## Linux kernel 7.3.5 (GPL-2.0)

`vmlinux-hvf`, release `7.3.5-micropod-cc`, SHA-256
`5a3cb6b86c7bdf12edf034a6fcacf54e02fca88d21d0eff42b1870413a757735`.

- **Source:** https://cdn.kernel.org/pub/linux/kernel/v7.x/linux-7.3.5.tar.xz, SHA-256
  `8f293f83d54f0b7b9be56863ebc5e4ea79d73e530b4ae55c572be97ef39f0990`
- **Configuration:** [`ci/kernel/7.3.5-micropod-cc.config`](../ci/kernel/7.3.5-micropod-cc.config),
  read out of the shipped kernel itself, which embeds it
- **Compiler:** gcc 15.2.0 and binutils 2.45.1, from Alpine Linux
- **Build:** copy the configuration to `.config`, then `make olddefconfig` and `make Image`
- **Patches:** none found, as below

The kernel was built on 21 November 2026 with the `full-cubic` profile of
[`ci/build-worker-kernel.sh`](../ci/build-worker-kernel.sh), as
[the notes of that day](../docs/benchmarks/2026-11-21/gamma-vm-scheduling.md) say. The script takes the
kernel.org archive and applies no patches. It has changed since: it now turns `CONFIG_IPVLAN` on,
and the shipped kernel has it off.

The shipped kernel was also compared with each patch in `ci/patches`. Its symbol table has none of
the functions they add, and the image has none of the settings. Its scheduler has no `BOUNDED_BUDDY` or
`SYNC_COLOCATE`, and its FUSE splice code calls only `filemap_splice_read`, as before
`upstream-splice.patch`. The build's own `PROVENANCE.json` isn't in this repository, so a patch that
nobody wrote down can't be ruled out this way.

## crun 1.31 (GPL-2.0-or-later, LGPL-2.1-or-later)

`crun-1.31-arm64` is the project's own static build, SHA-256
`f54fd58603ae031aa7a255af550bcffb035f28058aa1a971e6691b53f7f5a32e`.

- **Source:** https://github.com/containers/crun/releases/download/1.31/crun-1.31.tar.gz, commit
  `a84965e1278d08d6c75d5b8a41a3e72a7a11fa5b`
- **Build:** its `flake.nix` and `nix/`, with nixpkgs at commit
  `1d060086d60cb76a40cf37109f979d88a5bd6396`

It has these libraries inside. nixpkgs at that commit has the build recipe and patches of each.

- **glibc 2.44, nixpkgs patch level 57** (LGPL-2.1-or-later):
  https://ftp.gnu.org/gnu/glibc/glibc-2.44.tar.xz and `pkgs/development/libraries/glibc`
- **libseccomp 2.6.1** (LGPL-2.1):
  https://github.com/seccomp/libseccomp/releases/download/v2.6.1/libseccomp-2.6.1.tar.gz
- **systemd 262, the libsystemd part** (LGPL-2.1-or-later):
  https://github.com/systemd/systemd/archive/refs/tags/v262.tar.gz and
  `pkgs/os-specific/linux/systemd`

## QEMU 10.0.13 (GPL-2.0, with LGPL-2.1 and BSD parts)

`runner/emulators/qemu-x86_64` comes from Debian's package `qemu-user 10.0.13+ds-0+deb13u1`.

- **Source:** Debian source package `qemu 10.0.13+ds-0+deb13u1`,
  https://snapshot.debian.org/package/qemu/1:10.0.13+ds-0+deb13u1/

It is a static build. Debian's package names the source of each library inside it, at
`https://snapshot.debian.org/package/<name>/<version>/`:

- **glibc 2.41-12+deb13u3** and **glib2.0 2.84.4-3~deb13u5** (LGPL-2.1-or-later)
- **gcc-14 14.2.0-19**, for libgcc (GPL-3.0-or-later with the GCC Runtime Library Exception)
- **capstone 5.0.7-1~deb13u1** (BSD-3-Clause), **sysprof 48.0-2** (BSD-2-Clause-Patent) and
  **zlib 1:1.3.dfsg+really1.3.1-1** (Zlib), which don't ask for source

## e2fsprogs 1.47.4 (GPL-2.0, LGPL-2.0) and libblkid 2.42.3 (LGPL-2.1-or-later)

`e2fsprogs/` comes from Alpine Linux 3.24. [`ci/fetch-e2fsprogs.sh`](../ci/fetch-e2fsprogs.sh) has
the exact packages.

- **e2fsprogs 1.47.4-r0:** https://github.com/tytso/e2fsprogs/archive/v1.47.4.tar.gz
- **util-linux 2.42.3-r1:** https://www.kernel.org/pub/linux/utils/util-linux/v2.42/util-linux-2.42.3.tar.xz
- **Recipes:** https://github.com/alpinelinux/aports/tree/3.24-stable/main, in `e2fsprogs` and
  `util-linux`

## Alpine Linux 3.21.3, on the machine's disk

`hvf-base-disk.ext4.zst`. Each recipe holds Alpine's build script and patches at the commit that
built the package. The disk records the same commits in `/lib/apk/db/installed`.

- **alpine-baselayout 3.6.8-r1** (alpine-baselayout, alpine-baselayout-data): in the recipe, with two files from salsa.debian.org/md/netbase v6.4
  Recipe: https://github.com/alpinelinux/aports/tree/5f0cd7890349e7fe11128478ac506c709805224d/main/alpine-baselayout
- **apk-tools 2.14.6-r3** (apk-tools): https://gitlab.alpinelinux.org/alpine/apk-tools/-/archive/v2.14.6/apk-tools-v2.14.6.tar.gz
  Recipe: https://github.com/alpinelinux/aports/tree/41847d6ccff08940b5bf1ba0d6005e95897039f9/main/apk-tools
- **busybox 1.37.0-r12** (busybox, busybox-binsh, ssl_client): https://busybox.net/downloads/busybox-1.37.0.tar.bz2
  Recipe: https://github.com/alpinelinux/aports/tree/9c49608930ef6a9936750e9e39edec56b3db9cd5/main/busybox
- **ca-certificates 20261020-r0** (ca-certificates): https://gitlab.alpinelinux.org/alpine/ca-certificates/-/archive/20261020/ca-certificates-20261020.tar.bz2
  Recipe: https://github.com/alpinelinux/aports/tree/660f223b42ca35e7d2a76ce568e15c847b92d33d/main/ca-certificates
- **ca-certificates 20241121-r1** (ca-certificates-bundle): https://gitlab.alpinelinux.org/alpine/ca-certificates/-/archive/20241121/ca-certificates-20241121.tar.bz2
  Recipe: https://github.com/alpinelinux/aports/tree/707ff77afebd8ef5bd60f3a5dd1b08f8c480f531/main/ca-certificates
- **e2fsprogs 1.47.1-r1** (e2fsprogs, e2fsprogs-libs, libcom_err): https://github.com/tytso/e2fsprogs/archive/v1.47.1.tar.gz
  Recipe: https://github.com/alpinelinux/aports/tree/bc764c67f360d619df5289b5a96d4a3c186f55d3/main/e2fsprogs
- **gmp 6.3.0-r2** (gmp): https://gmplib.org/download/gmp/gmp-6.3.0.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/b324434270c040f53644c8698889c6e07206e790/main/gmp
- **iproute2 6.11.0-r0** (iproute2, iproute2-minimal, iproute2-ss, iproute2-tc): https://kernel.org/pub/linux/utils/net/iproute2/iproute2-6.11.0.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/68d979fa782e9566be4e4f037ea8f89e7942ddbf/main/iproute2
- **iptables 1.8.11-r1** (iptables, libxtables): https://www.netfilter.org/projects/iptables/files/iptables-1.8.11.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/c053e3bf85d1cc4ce331255722c0eaf8c89054d9/main/iptables
- **util-linux 2.40.4-r1** (libblkid, libuuid): https://www.kernel.org/pub/linux/utils/util-linux/v2.40/util-linux-2.40.4.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/67123673d9594a0de26838c585ce77ac2e75e7de/main/util-linux
- **elfutils 0.191-r0** (libelf): https://sourceware.org/elfutils/ftp/0.191/elfutils-0.191.tar.bz2
  Recipe: https://github.com/alpinelinux/aports/tree/73946d6789300358ecf5ef75975de57cef4df125/main/elfutils
- **libmnl 1.0.5-r2** (libmnl): https://www.netfilter.org/projects/libmnl/files/libmnl-1.0.5.tar.bz2
  Recipe: https://github.com/alpinelinux/aports/tree/fc95c59998285564fbcb0bfb2443898c62e10171/main/libmnl
- **libnftnl 1.2.8-r0** (libnftnl): https://netfilter.org/projects/libnftnl/files/libnftnl-1.2.8.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/40fd41dc44cf5714cee257d9d08e23de4825286a/main/libnftnl
- **musl 1.2.5-r9** (musl, musl-utils): https://musl.libc.org/releases/musl-1.2.5.tar.gz (its getconf, getent and iconv recipes hold GPL and BSD files)
  Recipe: https://github.com/alpinelinux/aports/tree/efd4d5df7be0ea48d98512671f676fc5ceb14899/main/musl
- **nftables 1.1.1-r0** (nftables): https://netfilter.org/projects/nftables/files/nftables-1.1.1.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/09bef361118bc0aba4bb2571ae665485ce9eff40/main/nftables
- **readline 8.2.13-r0** (readline): https://ftp.gnu.org/gnu/readline/readline-8.2.tar.gz with patches 001 to 013 from readline-8.2-patches/
  Recipe: https://github.com/alpinelinux/aports/tree/7dff18068fb2ef6694db4f7bdc447755187e74ab/main/readline
- **pax-utils 1.3.8-r1** (scanelf): https://dev.gentoo.org/~sam/distfiles/app-misc/pax-utils/pax-utils-1.3.8.tar.xz
  Recipe: https://github.com/alpinelinux/aports/tree/398a5aee3025ec8a4d0d761e448dc86ac777fa09/main/pax-utils

The disk is built from the newest packages of Alpine 3.21, so another release can carry other
versions. libcap2 and zstd-libs also offer the GPL, but are used under BSD-3-Clause.

## Go modules under the MPL 2.0

They are unchanged. Go's module mirror serves the source of each at
`https://proxy.golang.org/<module>/@v/<version>.zip`.

- `github.com/cyphar/filepath-securejoin v0.7.0`
- `github.com/hashicorp/go-cleanhttp v0.5.2`
- `github.com/hashicorp/go-immutable-radix/v2 v2.1.0`
- `github.com/hashicorp/go-retryablehttp v0.7.8`
- `github.com/hashicorp/golang-lru/v2 v2.0.7`
