#!/usr/bin/env python3
"""The source that goes beside a release, for the GPL, LGPL and MPL parts.

  source_archives.py build [--out DIR] [--only ID]   fetch, check and pack every source
  source_archives.py check RESOURCES_DIR             does the lock match what an app ships?
  source_archives.py pin                             record Debian's sources of the static QEMU

guest/sources.lock.json names each source, where its own project publishes it, and
its checksum. Nothing is packed that doesn't match. This never uploads anything.
Downloads are kept in MICROPOD_SOURCE_DOWNLOADS (default .build/source-downloads).
"""
import argparse
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.parse
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
LOCK = ROOT / "guest" / "sources.lock.json"
SNAPSHOT = "https://snapshot.debian.org"
SAFE_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9.+~_-]*")


class SourceError(Exception):
    pass


def digest(path, algorithm):
    h = hashlib.new(algorithm)
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def matches(path, entry):
    """True when the file has every checksum its entry pins (at least one)."""
    pins = [a for a in ("sha256", "sha512", "sha1") if entry.get(a)]
    if not pins:
        raise SourceError(f"{entry['name']} has no checksum in the lock")
    return path.is_file() and all(digest(path, a) == entry[a] for a in pins)


def fetch(entry, downloads):
    name = entry["name"]
    if not SAFE_NAME.fullmatch(name) or not entry["url"].startswith("https://"):
        raise SourceError(f"unsafe source entry {name!r}")
    dest = downloads / name
    if matches(dest, entry):
        return dest
    downloads.mkdir(parents=True, exist_ok=True)
    part = downloads / (name + ".part")
    try:
        done = subprocess.run(["curl", "--fail", "--location", "--silent", "--show-error", "--retry", "3",
                               "--proto", "=https", "--proto-redir", "=https", "--output", str(part), entry["url"]],
                              stderr=subprocess.PIPE, text=True)
        if done.returncode:
            raise SourceError(f"could not download {entry['url']}: {done.stderr.strip()}")
        if not matches(part, entry):
            raise SourceError(f"{entry['url']} isn't the file the lock names (checksum differs)")
        part.replace(dest)
    finally:
        part.unlink(missing_ok=True)
    return dest


def git(*args, cwd=None):
    done = subprocess.run(["git", *args], cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if done.returncode:
        raise SourceError(f"git {args[0]} failed: {done.stderr.decode(errors='replace').strip()}")
    return done.stdout


def git_tree(entry, downloads):
    """A tar of some paths at a commit. The commit's own hash is the check."""
    if not re.fullmatch(r"[0-9a-f]{40}", entry["commit"]) or not entry["repo"].startswith("https://"):
        raise SourceError(f"unsafe git entry {entry['name']!r}")
    clone = downloads / ("git-" + re.sub(r"[^a-z0-9]+", "-", entry["repo"].lower()))
    if not (clone / "HEAD").exists():
        clone.mkdir(parents=True, exist_ok=True)
        git("init", "--quiet", "--bare", str(clone))
        for key, value in (("remote.origin.url", entry["repo"]), ("remote.origin.promisor", "true"),
                           ("remote.origin.partialclonefilter", "blob:none")):
            git("config", key, value, cwd=clone)
    git("fetch", "--quiet", "--depth", "1", "--filter=blob:none", "origin", entry["commit"], cwd=clone)
    return git("archive", "--format=tar", f"--prefix={entry['name']}/", entry["commit"], "--", *entry["paths"], cwd=clone)


def add_bytes(tar, name, data):
    info = tarfile.TarInfo(name)
    info.size, info.mode = len(data), 0o644
    tar.addfile(info, io.BytesIO(data))


def add_file(tar, name, path):
    info = tarfile.TarInfo(name)
    info.size, info.mode = path.stat().st_size, 0o644
    with open(path, "rb") as f:
        tar.addfile(info, f)


def debian_files(component):
    debian = component.get("debian")
    if not debian:
        return []
    if not debian.get("packages"):
        raise SourceError(f"{component['id']}: Debian's sources aren't recorded yet; "
                          "run scripts/source_archives.py pin and commit guest/sources.lock.json")
    return [f for package in debian["packages"] for f in package["files"]]


def readme(component):
    lines = [f"Source of {component['title']}, as shipped in Micropod", "",
             f"Licences: {component['licences']}", component["note"], "", "Files and where each came from:"]
    for f in component.get("files", []) + debian_files(component):
        pin = next(a for a in ("sha256", "sha512", "sha1") if f.get(a))
        lines += [f"- {f['name']}", f"  {f['url']}", f"  {pin} {f[pin]}"]
    for g in component.get("git", []):
        lines += [f"- {g['name']}.tar: {', '.join(g['paths'])}", f"  {g['repo']} at {g['commit']}"]
    for path in component.get("repo_files", []):
        lines.append(f"- {Path(path).name}: {path} in Micropod's own repository")
    return "\n".join(lines) + "\n"


def pack(component, out, downloads):
    """One plain tar, the same bytes every time for the same lock."""
    base = f"micropod-source-{component['id']}"
    fetched = [(f["name"], fetch(f, downloads)) for f in component.get("files", []) + debian_files(component)]
    trees = [(g["name"] + ".tar", git_tree(g, downloads)) for g in component.get("git", [])]
    text = readme(component)
    dest = out / (base + ".tar")
    part = out / (base + ".tar.part")
    try:
        with tarfile.open(part, "w", format=tarfile.PAX_FORMAT) as tar:
            add_bytes(tar, f"{base}/README.txt", text.encode())
            for name, path in fetched:
                add_file(tar, f"{base}/{name}", path)
            for name, data in trees:
                add_bytes(tar, f"{base}/{name}", data)
            for path in component.get("repo_files", []):
                add_file(tar, f"{base}/{Path(path).name}", ROOT / path)
        part.replace(dest)
    finally:
        part.unlink(missing_ok=True)
    return dest


def build(lock, out, downloads, only=None):
    components = [c for c in lock["components"] if not only or c["id"] in only]
    if only and len(components) != len(set(only)):
        raise SourceError(f"no such part: {', '.join(sorted(set(only) - {c['id'] for c in components}))}")
    out.mkdir(parents=True, exist_ok=True)
    made, failed = [], []
    for component in components:
        try:
            made.append(pack(component, out, downloads))
            print(f"{made[-1].name}  {made[-1].stat().st_size / 1e6:.1f} MB", flush=True)
        except SourceError as error:
            failed.append(f"{component['id']}: {error}")
    if failed:
        raise SourceError("not every source is here:\n  " + "\n  ".join(failed))
    sums = "".join(f"{digest(p, 'sha256')}  {p.name}\n" for p in made)
    (out / "micropod-source-SHA256SUMS").write_text(sums)
    return made


def disk_packages(path):
    """The packages of an Alpine disk image: {name: [version, origin, commit]}."""
    with tempfile.TemporaryDirectory() as tmp:
        image = path
        if path.suffix == ".zst":
            zstd = shutil.which("zstd") or next((p for p in ("/opt/homebrew/bin/zstd", "/usr/local/bin/zstd")
                                                 if os.access(p, os.X_OK)), None)
            if not zstd:
                raise SourceError("zstd is needed to read the base disk (brew install zstd)")
            image = Path(tmp) / "disk"
            subprocess.run([zstd, "-dqf", str(path), "-o", str(image)], check=True)
        # apk's database is one plain text file, so its records can be read
        # straight from the image, without mounting it.
        record = re.compile(rb"\nP:([\w.+-]+)\nV:([\w.]+-r\d+)\nA:[^\0]{0,900}?\no:([\w.+-]+)\n"
                            rb"[^\0]{0,400}?\nc:([0-9a-f]{40})\n")
        packages, tail = {}, b""
        with open(image, "rb") as f:
            for block in iter(lambda: f.read(1 << 24), b""):
                data = tail + block
                if data.strip(b"\0"):
                    for m in record.finditer(data):
                        name, *rest = (g.decode() for g in m.groups())
                        packages[name] = rest
                tail = data[-4096:]
    return packages


def check(lock, resources):
    """Everything the app ships that asks for source must be what the lock covers."""
    wrong = []
    for component in lock["components"]:
        for name, want in component.get("covers", {}).items():
            path = resources / name
            if not path.is_file():
                wrong.append(f"{name} isn't there")
            elif digest(path, "sha256") != want:
                wrong.append(f"{name} isn't the build whose source the lock names ({component['title']})")
        disk = component.get("disk")
        if disk:
            path = resources / disk["file"]
            if not path.is_file():
                wrong.append(f"{disk['file']} isn't there")
                continue
            have, want = disk_packages(path), disk["packages"]
            for name in sorted(set(have) | set(want)):
                if have.get(name) != want.get(name):
                    wrong.append(f"{disk['file']} has {name} {(have.get(name) or ['no'])[0]}, "
                                 f"the lock has {(want.get(name) or ['none'])[0]}")
    if wrong:
        raise SourceError("the lock doesn't match what ships, so its source would be the wrong one:\n  "
                          + "\n  ".join(wrong) + "\nUpdate guest/sources.lock.json (docs/releasing.md, Source archives).")


def built_using(control):
    """[(source, version)] from a Debian control file's (Static-)Built-Using."""
    unfolded = re.sub(r"\n[ \t]+", " ", control)
    found = []
    for m in re.finditer(r"^(?:Static-)?Built-Using:(.*)$", unfolded, re.M):
        for item in filter(None, (i.strip() for i in m.group(1).split(","))):
            parts = re.fullmatch(r"([a-z0-9][a-z0-9.+-]*) \(= ([A-Za-z0-9.+~:-]+)\)", item)
            if not parts:
                raise SourceError(f"can't read {item!r} in the package's Built-Using")
            if parts.groups() not in found:
                found.append(parts.groups())
    return found


def curl_json(url):
    done = subprocess.run(["curl", "--fail", "--location", "--silent", "--show-error", "--retry", "3",
                           "--proto", "=https", "--proto-redir", "=https", url], stdout=subprocess.PIPE, check=True)
    return json.loads(done.stdout)


def snapshot_package(name, version, read=curl_json):
    """{file name: entry} of a Debian source package, and the name of its .dsc.

    snapshot knows a file by its contents, and lists every name those contents
    ever had: an unchanged part of an older upload has that upload's name too.
    """
    quoted = urllib.parse.quote(version, safe="")
    answer = read(f"{SNAPSHOT}/mr/package/{urllib.parse.quote(name)}/{quoted}/srcfiles?fileinfo=1")
    files = {}
    for item in answer["result"]:
        sha1 = item["hash"]
        for info in answer["fileinfo"][sha1]:
            if not re.fullmatch(r"[0-9a-f]{40}", sha1) or not SAFE_NAME.fullmatch(info["name"]):
                raise SourceError(f"{name} {version}: unexpected answer from {SNAPSHOT}")
            files[info["name"]] = {"name": info["name"], "url": f"{SNAPSHOT}/file/{sha1}", "sha1": sha1,
                                   "size": info["size"]}
    dsc = f"{name}_{version.split(':', 1)[-1]}.dsc"
    if dsc not in files:
        raise SourceError(f"{name} {version}: {SNAPSHOT} doesn't list {dsc}")
    return files, dsc


def dsc_sums(text):
    section = re.search(r"^Checksums-Sha256:[ \t]*\n((?:[ \t]+\S.*\n?)+)", text, re.M)
    if not section:
        raise SourceError("the .dsc has no SHA-256 checksums")
    return {name: sha for sha, _, name in (line.split() for line in section.group(1).splitlines())}


def pin(lock, downloads):
    for component in lock["components"]:
        debian = component.get("debian")
        if not debian:
            continue
        deb = fetch(debian["binary"], downloads)
        with tempfile.TemporaryDirectory() as tmp:
            subprocess.run(["ar", "x", str(deb.resolve())], cwd=tmp, check=True)
            member = next(Path(tmp).glob("control.tar.*"))
            control = subprocess.run(["tar", "-xOf", str(member), "./control"], stdout=subprocess.PIPE,
                                     check=True).stdout.decode()
        linked = built_using(control)
        if not linked:
            raise SourceError(f"{debian['binary']['name']} doesn't say which libraries are linked into it")
        packages = []
        for name, version in [tuple(debian["source"])] + [p for p in linked if p != tuple(debian["source"])]:
            files, dsc = snapshot_package(name, version)
            path = fetch(files[dsc], downloads)
            files[dsc]["sha256"] = digest(path, "sha256")
            sums = dsc_sums(path.read_text(encoding="utf-8", errors="replace"))
            missing = sorted(set(sums) - set(files))
            if missing:
                raise SourceError(f"{name} {version}: {SNAPSHOT} lacks {', '.join(missing)}")
            entries = [files[dsc]] + [dict(files[f], sha256=sums[f]) for f in sorted(sums)]
            packages.append({"source": name, "version": version, "files": entries})
            print(f"{name} {version}: {len(entries)} files", flush=True)
        debian["packages"] = packages
    LOCK.write_text(json.dumps(lock, indent=1) + "\n")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    b = commands.add_parser("build")
    b.add_argument("--out", type=Path, default=ROOT / "dist" / "sources")
    b.add_argument("--only", action="append", metavar="ID")
    commands.add_parser("check").add_argument("resources", type=Path)
    commands.add_parser("pin")
    args = parser.parse_args(argv)
    lock = json.loads(LOCK.read_text())
    downloads = Path(os.environ.get("MICROPOD_SOURCE_DOWNLOADS") or ROOT / ".build" / "source-downloads")
    try:
        if args.command == "build":
            build(lock, args.out, downloads, args.only)
        elif args.command == "check":
            check(lock, args.resources)
            print("The lock names the source of what this app ships.")
        else:
            pin(lock, downloads)
    except SourceError as error:
        print(f"source_archives: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
