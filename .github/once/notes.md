This page has no app. It has the source code and the licence texts of the open source parts inside **Micropod v0.24.19 and v0.24.20**. To install Micropod, use the [latest release](https://github.com/castlemilk/micropod/releases/latest).

Micropod carries a small Linux machine with programs under the GPL, LGPL and MPL, which ask for their source. These archives hold it, and they match both versions:

| File | What it holds |
| --- | --- |
| `micropod-source-linux.tar` | Linux 7.3.5, with the configuration of the shipped kernel |
| `micropod-source-crun.tar` | crun 1.31 and the libraries built into it |
| `micropod-source-qemu.tar` | QEMU 10.0.13 and the libraries built into it, as Debian packages them |
| `micropod-source-e2fsprogs.tar` | The disk tools: e2fsprogs 1.47.4 and util-linux 2.42.3 |
| `micropod-source-base-disk.tar` | The Alpine Linux 3.21.3 packages that ask for source, with their build recipes and patches |
| `micropod-source-go-mpl.tar` | The Go modules under the MPL 2.0 |
| `micropod-source-SHA256SUMS` | Checksums of the archives |

Each archive has a README that says where every file came from, with its checksum.

The licence texts match both versions too:

- `micropod-THIRD-PARTY-NOTICES.txt`: the Mac app
- `micropod-guest-NOTICE.txt`: the Linux machine
- `micropod-guest-SOURCES.md`: the list of sources

Micropod itself is under the [MIT licence](https://github.com/castlemilk/micropod/blob/master/LICENSE), and its source is in this repository.
