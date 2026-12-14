import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import verify_pages_seo as seo


class VerifyPagesSEOTests(unittest.TestCase):
    def test_valid_local_site_passes_all_checks(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for sub in ("", "benchmarks", "docs", "blog", "api"):
                d = root / sub if sub else root
                d.mkdir(parents=True, exist_ok=True)
                route = f"/{sub}/" if sub else "/"
                url = f"https://example.github.io/micropod{route}"
                (d / "index.html").write_text(
                    f"""<!doctype html>
<html lang="en">
<head>
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Micropod {sub or 'Home'}</title>
  <meta name="description" content="Linux VMs on Apple Silicon">
  <meta name="robots" content="index, follow">
  <link rel="canonical" href="{url}">
  <meta property="og:url" content="{url}">
  <meta property="og:title" content="Micropod">
  <script type="application/ld+json">{{"@context":"https://schema.org","@type":"SoftwareApplication","name":"Micropod"}}</script>
</head>
<body>
  <a class="skip-link" href="#main">Skip</a>
  <main id="main"><h1>Micropod</h1><img src="/icon.png" alt="Logo" width="64" height="64"></main>
</body>
</html>""",
                    encoding="utf-8",
                )
            (root / "icon.png").write_bytes(b"png")
            (root / "robots.txt").write_text(
                "User-agent: *\nAllow: /\nSitemap: https://example.github.io/micropod/sitemap.xml\n",
                encoding="utf-8",
            )
            (root / "llms.txt").write_text(
                "# Micropod\nRequires Apple Silicon macOS 26+. Download or install via getting-started.\n",
                encoding="utf-8",
            )
            (root / "sitemap.xml").write_text(
                """<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>https://example.github.io/micropod/</loc></url>
  <url><loc>https://example.github.io/micropod/benchmarks/</loc></url>
</urlset>""",
                encoding="utf-8",
            )
            rep = seo.audit_local_directory(root, "https://example.github.io/micropod/")
            self.assertEqual(rep["sitemap_count"], 2)
            self.assertEqual(rep["sitemap_missing_files"], [])
            self.assertTrue(rep["agent_navigation"]["has_llms_txt"])
            self.assertTrue(rep["agent_navigation"]["mentions_requirements"])
            for pg in rep["pages"]:
                self.assertEqual(pg["status"], 200)
                self.assertEqual(pg["errors"], [])
                self.assertEqual(pg["img_missing_alt"], 0)
                self.assertEqual(pg["img_missing_dimensions"], 0)

    def test_detects_canonical_mismatch_noindex_and_invented_jsonld_offers(self) -> None:
        html = """<!doctype html>
<html><head>
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Bad</title>
  <meta name="robots" content="noindex">
  <link rel="canonical" href="https://example.com/a">
  <meta property="og:url" content="https://example.com/b">
  <script type="application/ld+json">{"@type":"SoftwareApplication","offers":{"price":"0"},"aggregateRating":{"ratingValue":5}}</script>
</head><body><h1>Test</h1><img src="x.png"></body></html>"""
        audit = seo.parse_html_audit("/", 200, "https://example.com/a", html)
        self.assertGreaterEqual(len(audit.errors), 3)
        self.assertEqual(audit.img_missing_alt, 1)
        self.assertEqual(audit.img_missing_dimensions, 1)
        self.assertIn("offers", audit.jsonld_invented_fields)
        self.assertIn("aggregateRating", audit.jsonld_invented_fields)


if __name__ == "__main__":
    unittest.main()
