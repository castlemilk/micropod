# Deployed GitHub Pages SEO, Routing, Accessibility & Discovery Verification

**Verification Date**: 2026-12-14  
**Official Origin**: `https://castlemilk.github.io/micropod/`  
**Verifier Tool**: [`scripts/verify_pages_seo.py`](../scripts/verify_pages_seo.py) (automated unit tests in [`scripts/test_verify_pages_seo.py`](../scripts/test_verify_pages_seo.py))  
**Verification Boundary**: Live HTTP read-only inspection against the deployed GitHub Pages origin separated cleanly from `master` source inspection (`landing/`). No deployment or search-engine indexing submission was performed by this verification.

---

## 1. Host-Root Robots, Sitemap & Route Status (Live vs `master`)

| Resource | Live URL | Live HTTP Status | Live Findings | `master` (`landing/`) Status |
| --- | --- | ---: | --- | --- |
| Host-root `robots.txt` | `https://castlemilk.github.io/robots.txt` | `404` | No host-root `Disallow` block (per RFC 9309, 404 permits crawling) | External user root (not owned by project repo) |
| Project `robots.txt` | `https://castlemilk.github.io/micropod/robots.txt` | `200` | `Allow: /`, declares `Sitemap: https://castlemilk.github.io/micropod/sitemap.xml` | Identical |
| `sitemap.xml` | `https://castlemilk.github.io/micropod/sitemap.xml` | `200` | 23 URLs live (all valid under `/micropod/`) | 27 URLs (0 missing local files; includes Wave 2 blog post) |
| `llms.txt` | `https://castlemilk.github.io/micropod/llms.txt` | `200` | 4,344 bytes; states macOS/Apple Silicon requirements & install paths | Identical |
| Home `/` | `https://castlemilk.github.io/micropod/` | `200` | `canonical == og:url`, `robots: index, follow`, 1 `<h1>`, skip-link, viewport, valid `SoftwareApplication` JSON-LD | Identical |
| Benchmarks `/benchmarks/` | `https://castlemilk.github.io/micropod/benchmarks/` | `200` | `canonical == og:url`, 1 `<h1>`, skip-link, viewport | Identical |
| Docs `/docs/` | `https://castlemilk.github.io/micropod/docs/` | `200` | `canonical` matches route, 1 `<h1>`, skip-link, 3 content `<img>` have `alt`+`width`+`height` (4th is hidden lightbox placeholder `#ui-lightbox-img`) | `og:url` & `og:title` added in `master` |
| Blog `/blog/` | `https://castlemilk.github.io/micropod/blog/` | `200` | `canonical` matches route, 1 `<h1>`, skip-link, 5 post thumbnails with descriptive `alt` | Explicit `width`/`height` + `og:url` added in `master` |
| API `/api/` | `https://castlemilk.github.io/micropod/api/` | `200` | 1 `<h1>`, viewport meta present | `canonical`, `og:url`, `robots: index, follow`, and skip-link added in `master` |

---

## 2. Structured Data, Accessibility & Agent Navigation

- **Structured Data (`application/ld+json`)**: Home `/` emits a valid `SoftwareApplication` JSON-LD object declaring `name`, `applicationCategory`, `operatingSystem: "macOS 26+"`, `processorRequirements: "Apple Silicon (arm64)"`, `softwareVersion`, `url`, `downloadUrl`, and `releaseNotes` matching visible page text. Zero invented `offers`, `aggregateRating`, or `review` fields exist.
- **Accessibility & Narrow-Screen Journeys**: All 5 primary routes set `<meta name="viewport" content="width=device-width, initial-scale=1">`, expose a single semantic `<h1>`, include `<a class="skip-link" href="#main">` (present on all 5 routes in `master`), and provide non-empty descriptive `alt` attributes on every visible image (`0` missing `alt`).
- **Ordinary Agent Navigation**: Standard HTML links and `/micropod/llms.txt` expose hardware/OS requirements (`macOS 26+`, `Apple Silicon`), download/install commands, and docs/API/benchmark routes without requiring custom browser protocols (`llms.txt` / WebMCP treated strictly as optional convenience, not ranking prerequisites).

---

## 3. Explicit Measurement Boundaries & Discovery Funnel Baseline

The following production telemetry cannot be observed anonymously from HTTP fetches and is explicitly recorded as **unavailable without authorized property credentials** (not treated as technical failures):

- **Google Search Console coverage & query impressions**: Requires authorized owner access to the `https://castlemilk.github.io/micropod/` Search Console property.
- **Field Core Web Vitals (CrUX LCP / INP / CLS)**: Requires CrUX/Search Console field data once origin traffic meets CrUX thresholds; local static audit verifies zero CLS-inducing missing dimensions on content images in `master`.

### Separated Aggregate Discovery & Activation Funnel Measures

| Stage | Metric Definition | Current Baseline Source |
| --- | --- | --- |
| 1. Search Impressions | Aggregate Search Console impressions for `/micropod/*` queries | Unavailable (pending Search Console property read) |
| 2. Qualified Visits | Sessions landing on `/micropod/`, `/benchmarks/`, `/docs/`, or `/blog/` | Unavailable (static GitHub Pages, no first-party JS tracker) |
| 3. Intent Actions | Clicks/downloads of `Micropod.dmg` or `scripts/install.sh` / Homebrew tap | GitHub Releases download counts (`v0.23.x`) |
| 4. Actual Activations | First successful `micropod status` / HVF machine boot post-install | Local opt-in telemetry / Sparkle appcast checks (`appcast.xml`) |
