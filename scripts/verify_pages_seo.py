#!/usr/bin/env python3
"""Verify GitHub Pages SEO, routing, structured data, accessibility, and agent navigation.

Supports both offline verification of a local static site directory (--root)
and live HTTP verification against the deployed origin (--live).
"""

from __future__ import annotations

import argparse
import html.parser
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from dataclasses import asdict, dataclass, field
from pathlib import Path


@dataclass
class PageAudit:
    route: str
    status: int
    final_url: str
    title: str = ""
    description: str = ""
    canonical: str = ""
    og_url: str = ""
    og_title: str = ""
    robots_meta: str = ""
    has_viewport: bool = False
    has_skip_link: bool = False
    h1_count: int = 0
    img_total: int = 0
    img_missing_alt: int = 0
    img_missing_dimensions: int = 0
    jsonld_types: list[str] = field(default_factory=list)
    jsonld_invented_fields: list[str] = field(default_factory=list)
    broken_local_links: list[str] = field(default_factory=list)
    errors: list[str] = field(default_factory=list)


class _SEOHTMLParser(html.parser.HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self.in_title = False
        self.in_jsonld = False
        self.title_parts: list[str] = []
        self.jsonld_blocks: list[str] = []
        self._cur_jsonld: list[str] = []
        self.meta: dict[str, str] = {}
        self.canonical = ""
        self.has_skip_link = False
        self.h1_count = 0
        self.links: list[str] = []
        self.assets: list[str] = []
        self.images: list[dict[str, str]] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        attr_map = {k.lower(): (v or "") for k, v in attrs}
        t = tag.lower()
        if t == "title":
            self.in_title = True
        elif t == "h1":
            self.h1_count += 1
        elif t == "meta":
            key = (attr_map.get("name") or attr_map.get("property") or "").lower()
            if key:
                self.meta[key] = attr_map.get("content", "")
        elif t == "link":
            rel = attr_map.get("rel", "").lower().split()
            href = attr_map.get("href", "")
            if "canonical" in rel:
                self.canonical = href
            if "stylesheet" in rel and href:
                self.assets.append(href)
        elif t == "a":
            href = attr_map.get("href", "")
            if href:
                self.links.append(href)
            if "skip-link" in attr_map.get("class", "") or href == "#main":
                self.has_skip_link = True
        elif t == "img":
            self.images.append(attr_map)
            if attr_map.get("src"):
                self.assets.append(attr_map["src"])
        elif t == "script":
            if attr_map.get("type", "").lower() == "application/ld+json":
                self.in_jsonld = True
                self._cur_jsonld = []
            elif attr_map.get("src"):
                self.assets.append(attr_map["src"])

    def handle_endtag(self, tag: str) -> None:
        t = tag.lower()
        if t == "title":
            self.in_title = False
        elif t == "script" and self.in_jsonld:
            self.in_jsonld = False
            self.jsonld_blocks.append("".join(self._cur_jsonld).strip())
            self._cur_jsonld = []

    def handle_data(self, data: str) -> None:
        if self.in_title:
            self.title_parts.append(data)
        if self.in_jsonld:
            self._cur_jsonld.append(data)


FORBIDDEN_JSONLD_KEYS = {"aggregateRating", "review", "offers"}


def parse_html_audit(
    route: str,
    status: int,
    final_url: str,
    body: str,
    local_root: Path | None = None,
    page_file: Path | None = None,
) -> PageAudit:
    p = _SEOHTMLParser()
    p.feed(body)
    audit = PageAudit(
        route=route,
        status=status,
        final_url=final_url,
        title="".join(p.title_parts).strip(),
        description=p.meta.get("description", ""),
        canonical=p.canonical,
        og_url=p.meta.get("og:url", ""),
        og_title=p.meta.get("og:title", ""),
        robots_meta=p.meta.get("robots", ""),
        has_viewport="width=device-width" in p.meta.get("viewport", ""),
        has_skip_link=p.has_skip_link,
        h1_count=p.h1_count,
        img_total=len(p.images),
    )
    for img in p.images:
        if "alt" not in img:
            audit.img_missing_alt += 1
        if not img.get("width") or not img.get("height"):
            audit.img_missing_dimensions += 1

    if "noindex" in audit.robots_meta.lower():
        audit.errors.append(f"unexpected noindex robots meta: {audit.robots_meta}")
    if audit.canonical and audit.og_url and audit.canonical != audit.og_url:
        audit.errors.append(f"canonical ({audit.canonical}) != og:url ({audit.og_url})")
    if not audit.title:
        audit.errors.append("missing <title>")
    if not audit.has_viewport:
        audit.errors.append("missing responsive viewport meta")

    for block in p.jsonld_blocks:
        if not block:
            continue
        try:
            obj = json.loads(block)
        except json.JSONDecodeError as exc:
            audit.errors.append(f"invalid JSON-LD: {exc}")
            continue
        items = obj if isinstance(obj, list) else [obj]
        for item in items:
            if not isinstance(item, dict):
                continue
            t = str(item.get("@type", ""))
            if t:
                audit.jsonld_types.append(t)
            for bad in sorted(FORBIDDEN_JSONLD_KEYS):
                if bad in item:
                    audit.jsonld_invented_fields.append(bad)
                    audit.errors.append(f"unverified JSON-LD field present: {bad}")

    if local_root is not None and page_file is not None:
        base_dir = page_file.parent
        for ref in p.links + p.assets:
            if ref.startswith(("http://", "https://", "mailto:", "#", "data:", "javascript:")):
                continue
            clean = ref.split("#", 1)[0].split("?", 1)[0]
            if not clean:
                continue
            target = (local_root / clean.lstrip("/")) if clean.startswith("/") else (base_dir / clean)
            target = target.resolve()
            if target.is_dir():
                target = target / "index.html"
            if not target.exists():
                audit.broken_local_links.append(ref)
                audit.errors.append(f"broken local reference: {ref}")
    return audit


def parse_sitemap_urls(sitemap_xml: str) -> list[str]:
    root = ET.fromstring(sitemap_xml)
    urls: list[str] = []
    for elem in root.iter():
        if elem.tag.endswith("loc") and elem.text:
            urls.append(elem.text.strip())
    return urls


def audit_local_directory(root_dir: Path, origin: str) -> dict:
    origin_clean = origin.rstrip("/")
    pages: list[PageAudit] = []
    key_routes = ["/", "/benchmarks/", "/docs/", "/blog/", "/api/"]
    for route in key_routes:
        rel = route.strip("/")
        page_file = root_dir / rel / "index.html" if rel else root_dir / "index.html"
        if not page_file.exists():
            pages.append(PageAudit(route=route, status=404, final_url=origin_clean + route, errors=["missing page file"]))
            continue
        html_text = page_file.read_text(encoding="utf-8")
        pages.append(
            parse_html_audit(
                route=route,
                status=200,
                final_url=origin_clean + route,
                body=html_text,
                local_root=root_dir,
                page_file=page_file,
            )
        )

    sitemap_path = root_dir / "sitemap.xml"
    sitemap_urls: list[str] = []
    sitemap_missing_files: list[str] = []
    if sitemap_path.exists():
        sitemap_urls = parse_sitemap_urls(sitemap_path.read_text(encoding="utf-8"))
        for url in sitemap_urls:
            if url.startswith(origin_clean + "/"):
                rel_path = url[len(origin_clean) + 1 :]
                cand = root_dir / rel_path if rel_path else root_dir / "index.html"
                if cand.is_dir():
                    cand = cand / "index.html"
                if not cand.exists():
                    sitemap_missing_files.append(url)

    robots_text = (root_dir / "robots.txt").read_text(encoding="utf-8") if (root_dir / "robots.txt").exists() else ""
    llms_text = (root_dir / "llms.txt").read_text(encoding="utf-8") if (root_dir / "llms.txt").exists() else ""
    agent_signals = {
        "has_llms_txt": bool(llms_text),
        "mentions_requirements": bool(re.search(r"apple silicon|macos", llms_text, re.I)),
        "mentions_install_next_action": bool(re.search(r"install|download|getting-started", llms_text, re.I)),
    }
    return {
        "mode": "local",
        "origin": origin_clean + "/",
        "pages": [asdict(pg) for pg in pages],
        "sitemap_count": len(sitemap_urls),
        "sitemap_missing_files": sitemap_missing_files,
        "project_robots_txt_present": bool(robots_text),
        "project_robots_references_sitemap": "sitemap.xml" in robots_text.lower(),
        "agent_navigation": agent_signals,
    }


def fetch_url(url: str, timeout: float = 15.0) -> tuple[int, str, dict[str, str], str]:
    req = urllib.request.Request(url, headers={"User-Agent": "Micropod-SEO-Verifier/1.0"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            body = resp.read().decode("utf-8", errors="replace")
            headers = {k.lower(): v for k, v in resp.headers.items()}
            return resp.status, resp.geturl(), headers, body
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace") if exc.fp else ""
        headers = {k.lower(): v for k, v in exc.headers.items()} if exc.headers else {}
        return exc.code, url, headers, body


def audit_live_origin(origin: str) -> dict:
    origin_clean = origin.rstrip("/")
    parsed = urllib.parse.urlparse(origin_clean)
    host_root = f"{parsed.scheme}://{parsed.netloc}"

    host_robots_status, host_robots_url, _, host_robots_body = fetch_url(host_root + "/robots.txt")
    proj_robots_status, proj_robots_url, _, proj_robots_body = fetch_url(origin_clean + "/robots.txt")
    sitemap_status, _, _, sitemap_body = fetch_url(origin_clean + "/sitemap.xml")
    llms_status, _, _, llms_body = fetch_url(origin_clean + "/llms.txt")

    sitemap_urls = parse_sitemap_urls(sitemap_body) if sitemap_status == 200 else []
    pages: list[PageAudit] = []
    for route in ["/", "/benchmarks/", "/docs/", "/blog/", "/api/"]:
        status, final_url, _, body = fetch_url(origin_clean + route)
        pages.append(parse_html_audit(route=route, status=status, final_url=final_url, body=body))

    return {
        "mode": "live",
        "origin": origin_clean + "/",
        "host_root_robots": {
            "url": host_robots_url,
            "status": host_robots_status,
            "blocks_micropod": "disallow: /micropod" in host_robots_body.lower(),
            "snippet": host_robots_body[:300].strip(),
        },
        "project_robots": {
            "url": proj_robots_url,
            "status": proj_robots_status,
            "references_sitemap": "sitemap.xml" in proj_robots_body.lower(),
        },
        "sitemap": {
            "status": sitemap_status,
            "url_count": len(sitemap_urls),
            "sample_urls": sitemap_urls[:10],
        },
        "llms_txt": {
            "status": llms_status,
            "length": len(llms_body),
            "mentions_requirements": bool(re.search(r"apple silicon|macos", llms_body, re.I)),
            "mentions_install": bool(re.search(r"install|download|getting-started", llms_body, re.I)),
        },
        "pages": [asdict(pg) for pg in pages],
        "unavailable_measurements": [
            "Google Search Console coverage/impressions (requires owner OAuth/property access)",
            "CrUX field LCP/INP/CLS (not collected locally; requires Search Console / CrUX API)",
        ],
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Verify GitHub Pages SEO and accessibility.")
    parser.add_argument("--origin", default="https://castlemilk.github.io/micropod/")
    parser.add_argument("--root", type=Path, default=None, help="Local static directory to audit.")
    parser.add_argument("--live", action="store_true", help="Fetch live HTTP responses from --origin.")
    args = parser.parse_args(argv)

    if args.live:
        report = audit_live_origin(args.origin)
    elif args.root is not None:
        report = audit_local_directory(args.root, args.origin)
    else:
        parser.error("specify either --root <dir> or --live")
        return 2

    print(json.dumps(report, indent=2))
    failed = any(pg["errors"] or pg["status"] != 200 for pg in report["pages"])
    if report.get("sitemap_missing_files"):
        failed = True
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
