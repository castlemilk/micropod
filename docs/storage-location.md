# Storage location: putting runtime data on another volume

Micropod's bulk lives in two trees:

| Tree | Default | Holds |
|---|---|---|
| `container` | `~/Library/Application Support/com.apple.container` | images, container root filesystems, volumes (cache goldens, workspaces), the k3s VM |
| `micropod` | `~/.micropod/{sandbox,native,k8s,builds,backup,loads}` | sandbox rootfs cache and clones, checkpoints, the native k8s VM, build contexts |

On a rig whose internal disk is full, move both to another local APFS
volume, such as an external drive:

```sh
micropod storage volumes                                  # drives: kind, format, free space, UUID
micropod storage set "Rig SSD" --migrate                  # by drive name or UUID: its Micropod folder
micropod storage set /Volumes/External/micropod --migrate # stop runtime, copy, link, start
micropod storage show                                     # where each tree is now
micropod storage remove-old                               # once happy: delete the internal copies
```

The same is in the app under **Settings → Storage Location**.

## How it works

`set` stops the container runtime, copies each tree under the new directory
(or starts it empty without `--migrate`), moves the original
aside as `<path>.pre-relocate`, and replaces the default path with a
**symlink** to the new location. Then it starts the runtime again.

The copy keeps holes in sparse files. The hvf machine's `disk.ext4` and
`caches.ext4` are 64–128 GiB sparse files that hold far less data. `ditto`,
which earlier versions used, writes their holes out as zeros. On macOS 26 a
1 GiB file holding 64 KiB of data came out of `ditto` with 1 GiB allocated,
and out of the current copy (`copyfile` with `COPYFILE_DATA_SPARSE`) with
64 KiB. Hard links and symbolic links stay links. APFS clones become separate
files. Sockets are skipped, because the runtime recreates them.

The symlink is the setting. Apple `container` 1.5.0's `system start`
defaults `--app-root` to `ApplicationRoot.defaultPath` and does not read
`CONTAINER_APP_ROOT`, so a flag or environment variable would be lost by the
next plain `container system start`, whether from this app, a script, or the
Cuttlefish agent's runtime repair. Every one of them follows the link. Each
micropod tree moves whole, so the sandbox engine's APFS clones stay on a
single volume.

## Requirements and safety

- The volume must be **APFS**: container disks are sparse, and the sandbox
  clones with `clonefile`. `validate` refuses other formats, unmounted
  `/Volumes/<name>` paths, and directories inside the data being moved.
- **Keep the drive connected.** If it is missing, the links dangle, the
  runtime fails to start rather than silently recreating data on the
  internal disk, and `micropod storage show` (exit 1) and Settings name the
  volume to mount.
- Nothing is deleted automatically: the internal copies stay until
  `micropod storage remove-old`. `micropod storage reset [--migrate]` moves
  everything back.
- Running containers stop while the runtime restarts.
- **Stop the hvf machine first** with `micropod machine stop`. `set`, `reset`
  and `relink` refuse while its supervisor runs. They stop only Apple's
  `container` runtime, and the machine holds its disk images open: a copy
  taken then would be inconsistent, and the moved-aside original would keep
  receiving the machine's writes.
- A move holds the machine's supervisor lock and a relocation lock
  (`~/.micropod/storage-relocation.lock`) from before the first copy until
  the last link is in place. No supervisor can start meanwhile, and a request
  that would start the machine fails with "Micropod's runtime data is being
  moved" instead of waiting.
- Every other writer of the machine's tree holds the relocation lock shared
  for its whole run: machine.json edits (the caches-policy API and CLI,
  volume and host-access commands, resize), disk grow, install, and payload
  updates and activations. A writer refuses while a move runs, with the
  same message. A move refuses while a writer runs, and names it.
- Each copy goes to a staging directory and is checked before anything points
  at it. The check compares every entry's type, permissions, flags, size,
  modification time, link target and extended attributes, and a SHA-256 of
  each file's contents. The SHA-256 reads both copies in full, holes
  included: for the machine's disk images that is about 450 GiB, a few
  minutes. The CLI prints the size, an estimate and progress.
- A copy that fails or does not match is removed at once, including its
  read-only directories (`versions/<v>` is 0555). A partial copy does not
  keep the disk full, and the next run starts clean. A copy that was placed
  but no longer matches its source when the move is run again (the machine
  ran in between) is removed and made again. The removal works only on a
  staging or target path derived from the layout, and never on `/`, the home
  directory, `~/.micropod` or live data. It walks by descriptor, never
  follows a link, and never enters another volume.
- When the original was already moved aside (`.pre-relocate`), the move
  never removes its verified copy. If something recreated the default path
  meanwhile (an install or setup), it stops and asks you to move that
  directory away. The same `storage set` then links the copy.
- `set` records each tree's step in `~/.micropod/storage-move.json`. Running
  the same `set` again after a crash or a full disk continues from there.
  Before dropping the link to an earlier location, it records that
  location. A run cut short right after the drop then checks its copy
  against the earlier location, never deletes it, and finishes the link.
  `remove-old` deletes nothing while a moved-aside copy may be the only one.
  It needs the default path to link to the moved data, and a finished move to
  the configured location on record (a missing journal counts as
  unfinished). For a move that copied the data, the linked directory must
  not be empty. It removes read-only directories inside the copy too.
- `reset` marks an unfinished move abandoned, so a later `set` to the same
  location starts fresh instead of resuming it.
- After `reset --migrate`, the `.pre-relocate` copies are the originals from
  before the first move. They are stale, because the reset put the moved
  data back at the default paths. `reset` prints each one with its size.
  `remove-old` never deletes them, and says the same. Check before deleting
  one yourself: `du -sh` the default path and the copy, and confirm the
  engine starts from the default path (`micropod machine status`). Then run
  `chmod -R u+w <copy> && rm -rf <copy>`.
- `reset --migrate` first checks that the moved data is reachable and fits on
  the internal disk. It refuses, changing nothing, when the drive is locked
  or disconnected. Each tree is copied next to its default path, checked,
  then swapped with the link in one step. The setting is cleared only when
  every tree is back, so a run cut short is repeated, not restarted.

## Cuttlefish rigs

The Cuttlefish agent keeps its own host caches and storage volume under
`~/.cuttlefish`. Move those with the rig's own settings, not this one:
`CUTTLEFISH_STORAGE_VOLUME` in `~/.cuttlefish/rig.conf`, and the cache
host-dir root `CUTTLE_CACHE_HOST_DIR`. Micropod-mode rigs keep their cache
goldens as container volumes, so they move with the `container` tree.

## Picking a drive in the app

Settings → Storage Location lists the Mac's drives as cards: internal,
external (Thunderbolt/USB) and removable, with format, free space and a usage
bar. It refreshes as drives mount, unmount or are renamed. System volumes,
Time Machine backups, mounted disk images and network shares are not offered;
non-APFS drives are shown but disabled ("Needs APFS — format with Disk
Utility"). A click selects the drive's `Micropod` folder ("Choose a folder…"
picks any other); the move is refused before anything stops when the data,
plus headroom, will not fit.

The chosen drive is remembered by volume UUID. If it is disconnected, a red
banner says the runtime is stopped until it is back. If it comes back at a
different mount point (renamed, or `/Volumes/<name> 1`), "Reconnect" — or
`micropod storage relink` — points the data at it again and starts the
runtime.

## Storage ownership, accounting, and disk format decision

Micropod distinguishes persistent user/cluster stores from disposable caches and
separates logical size, distinct content, stored representations, allocated
blocks, and non-additive APFS copy-on-write clones:

| Store domain | Default location | Format / version | Disposable cache? | Overlap / accounting rule |
|---|---|---|---|---|
| `hvf-disk` | `~/.micropod/hvf/disk.ext4` | Sparse RAW ext4 | No (persistent) | Sparse logical capacity >> allocated blocks (`st_blocks * 512`) |
| `hvf-caches` | `~/.micropod/hvf/caches.ext4` | Sparse RAW ext4 | Yes (LRU-managed) | Reclaimed to host via `micropod cache reclaim` (`fstrim` + hole punch) |
| `named-volumes` | `com.apple.container` volumes | Sparse RAW ext4 | No (persistent) | Golden images owned by named volumes; protected by `VolumeLocks` |
| `volume-clones` | `~/Library/Application Support/micropod/volume-clones/` | APFS CoW `clonefile` | No (container-owned) | **Non-additive**: extents overlap golden images; never summed into unique physical totals |
| `sandbox-base-images` | `~/.micropod/sandbox/images/` | Exact-byte keyed ext4 | Yes (rebuildable) | Keyed by digest + exact byte suffix (`g`/`m`/`b`) so non-MiB sizes never collide |
| `sandbox-checkpoints` | `~/.micropod/sandbox/checkpoints/` | Versioned ext4 + JSON | No (user-owned) | Disk image + SHA-256 verified metadata; not memory-state VM snapshots |
| `build-contexts` | `~/.micropod/builds/cache/` | Manifest v1 + context tree | Yes (cap-enforced) | Single unified path-logical cap basis across insert, evict, and restart |
| `sharedfs-chunks` | `~/.micropod/sharedfs/chunks/` | Content-addressed LZ4 (`MCZ1`) / raw (`MCZ0`) | Yes (cap + pin guarded) | Tracks stored bytes vs identity bytes separately |
| `sharedfs-views` | `~/.micropod/sharedfs/views/` | APFS CoW views | Yes (mount-scoped) | **Non-additive**: extents overlap host source trees |
| `k8s-state` | `~/.micropod/k8s/` | k3s config/state + kubeconfig | No (cluster-owned) | Preserved across `k8s stop`/`up`; removed only by explicit `k8s reset` |

### ASIF vs RAW/APFS evaluation (no-go decision)

Micropod retains **sparse RAW ext4 images on APFS** (`clonefile` +
`COPYFILE_DATA_SPARSE` + virtio-blk discard/hole-punch) rather than adopting
Apple Sparse Image Format (ASIF) at this time:

1. **OS compatibility**: ASIF requires macOS 26+ APIs, whereas Micropod targets
   macOS 14+ across developer and CI machines.
2. **Existing APFS parity**: sparse RAW files on APFS already provide O(1) CoW
   cloning (`clonefile`), hole-preserving copies (`COPYFILE_DATA_SPARSE`), and
   in-place host reclamation (`F_PUNCHHOLE` / virtio-blk discard) without an
   additional container header layer.
3. **Recovery and portability**: RAW ext4 images are directly verifiable with
   streaming SHA-256 checksums and standard Linux/macOS tooling (`e2fsck`,
   `VolumeBackup`). Any future ASIF adoption requires measured capacity/latency
   evidence and an explicit cross-version migration plan.

## Verifiable volume backup and restore

Named volumes can be exported to portable, checksum-verified archives and
restored atomically:

```sh
micropod volume backup my-data ./backups/my-data          # requires quiesced volume (refuses active writers)
micropod volume backup my-data ./backups/my-data --allow-live  # explicit crash-consistent snapshot
micropod volume verify ./backups/my-data                  # checks manifest schema + full SHA-256
micropod volume restore ./backups/my-data ./restored.img  # verifies before staging + atomic rename
micropod volume restore ./backups/my-data my-data --volume --replace  # atomic replace after quiescence check
```

- Every archive writes `volume.img` and a versioned `manifest.json` (schema,
  `minRestoreSchema`, format, logical/allocated sizes, SHA-256, POSIX
  permissions, and consistency mode) using bounded 256 KiB streaming I/O and
  `F_FULLFSYNC` durability before atomic publication.
- `restore` verifies schema compatibility and the full SHA-256 digest before
  staging a sibling temporary file; on corrupt archives, incompatible schemas,
  insufficient space, or write interruption, the existing destination image is
  left untouched.
