// SEO, routing, link integrity, accessibility, and capability-catalog parity
// guards for landing/ and docs/ (#107, #108).
//
//   node --test scripts/landing_seo.test.mjs
import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join, normalize, relative, resolve } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = fileURLToPath(new URL("..", import.meta.url));
const LANDING = join(ROOT, "landing");
const ORIGIN_PREFIX = "https://castlemilk.github.io/micropod/";

function walkFiles(dir, predicate, acc = []) {
    for (const entry of readdirSync(dir)) {
        const full = join(dir, entry);
        const st = statSync(full);
        if (st.isDirectory()) {
            walkFiles(full, predicate, acc);
        } else if (predicate(full)) {
            acc.push(full);
        }
    }
    return acc;
}

function expectedCanonical(htmlFile) {
    const rel = relative(LANDING, htmlFile).replaceAll("\\", "/");
    if (rel === "index.html") return ORIGIN_PREFIX;
    if (rel.endsWith("/index.html")) return ORIGIN_PREFIX + rel.slice(0, -"index.html".length);
    return ORIGIN_PREFIX + rel;
}

function resolveLandingTarget(fromFile, rawHref) {
    const cleaned = rawHref.split("#")[0].split("?")[0].trim();
    if (!cleaned) return null;
    if (cleaned.startsWith(ORIGIN_PREFIX)) {
        const rel = cleaned.slice(ORIGIN_PREFIX.length);
        return join(LANDING, rel || "index.html");
    }
    if (/^(?:https?:|mailto:|tel:|data:|javascript:)/i.test(cleaned)) return null;
    if (cleaned.startsWith("/micropod/")) {
        return join(LANDING, cleaned.slice("/micropod/".length) || "index.html");
    }
    if (cleaned.startsWith("/")) return null;
    return resolve(dirname(fromFile), cleaned);
}

function landingFileExists(target) {
    if (!target) return true;
    const norm = normalize(target);
    if (!norm.startsWith(LANDING)) return true;
    if (existsSync(norm)) {
        if (statSync(norm).isDirectory()) {
            return existsSync(join(norm, "index.html"));
        }
        return true;
    }
    return false;
}

test("every landing HTML page declares canonical, OG, Twitter, lang, and sized img tags", () => {
    const htmlFiles = walkFiles(
        LANDING,
        (f) => f.endsWith(".html") && !f.endsWith("proto-reference.html") && !f.includes("/diagrams/"),
    );
    assert.ok(htmlFiles.length >= 15, `expected landing + blog + docs + api HTML pages, found ${htmlFiles.length}`);

    for (const file of htmlFiles) {
        const rel = relative(ROOT, file);
        const html = readFileSync(file, "utf8");
        const wantCanonical = expectedCanonical(file);

        assert.match(html, /<html\b[^>]*\blang="en"/i, `${rel}: missing lang="en"`);
        assert.match(html, /<title>[^<]+<\/title>/i, `${rel}: missing <title>`);
        assert.match(html, /<meta\s+name="description"\s+content="[^"]+"/i, `${rel}: missing meta description`);

        const canonical = /<link\s+rel="canonical"\s+href="([^"]+)"/i.exec(html)?.[1];
        assert.equal(canonical, wantCanonical, `${rel}: canonical URL mismatch`);

        const ogUrl = /<meta\s+property="og:url"\s+content="([^"]+)"/i.exec(html)?.[1];
        assert.equal(ogUrl, wantCanonical, `${rel}: og:url must match canonical`);

        const ogType = /<meta\s+property="og:type"\s+content="([^"]+)"/i.exec(html)?.[1];
        if (rel.startsWith("landing/blog/") && rel !== "landing/blog/index.html") {
            assert.equal(ogType, "article", `${rel}: blog posts must use og:type=article`);
        } else {
            assert.equal(ogType, "website", `${rel}: non-post pages must use og:type=website`);
        }

        assert.match(html, /<meta\s+property="og:title"\s+content="[^"]+"/i, `${rel}: missing og:title`);
        assert.match(html, /<meta\s+property="og:description"\s+content="[^"]+"/i, `${rel}: missing og:description`);
        assert.match(html, /<meta\s+property="og:image"\s+content="https:\/\/castlemilk\.github\.io\/micropod\/[^"]+"/i, `${rel}: missing og:image`);
        assert.match(html, /<meta\s+name="twitter:card"\s+content="summary(?:_large_image)?"/i, `${rel}: missing twitter:card`);

        // Every rendered <img> tag (with a non-empty src) must declare alt, width, and height to prevent CLS.
        for (const match of html.matchAll(/<img\b([^>]*)>/gi)) {
            const attrs = match[1];
            assert.match(attrs, /\balt="/i, `${rel}: <img> missing alt attribute: ${match[0]}`);
            if (/\bsrc=""/i.test(attrs)) continue;
            assert.match(attrs, /\bwidth="\d+"/i, `${rel}: <img> missing width attribute: ${match[0]}`);
            assert.match(attrs, /\bheight="\d+"/i, `${rel}: <img> missing height attribute: ${match[0]}`);
        }
    }
});

test("every internal link across landing HTML, markdown, llms.txt, and sitemap.xml resolves to an existing file", () => {
    const broken = [];

    // 1. sitemap.xml
    const sitemap = readFileSync(join(LANDING, "sitemap.xml"), "utf8");
    const sitemapURLs = [...sitemap.matchAll(/<loc>([^<]+)<\/loc>/g)].map((m) => m[1].trim());
    assert.ok(sitemapURLs.length >= 20, "sitemap.xml must list core site routes");
    for (const url of sitemapURLs) {
        const target = resolveLandingTarget(join(LANDING, "sitemap.xml"), url);
        if (!landingFileExists(target)) {
            broken.push(`landing/sitemap.xml -> ${url}`);
        }
    }

    // 2. HTML tag href/src attributes (skip generated proto-reference.html)
    const htmlFiles = walkFiles(
        LANDING,
        (f) => f.endsWith(".html") && !f.endsWith("proto-reference.html"),
    );
    for (const file of htmlFiles) {
        const html = readFileSync(file, "utf8");
        for (const match of html.matchAll(/<(?:a|link|img|script|iframe|source)\b[^>]*\b(?:href|src)="([^"]+)"/gi)) {
            const href = match[1];
            const target = resolveLandingTarget(file, href);
            if (!landingFileExists(target)) {
                broken.push(`${relative(ROOT, file)} -> ${href}`);
            }
        }
    }

    // 3. Markdown and llms*.txt links pointing inside landing/
    const docFiles = walkFiles(LANDING, (f) => f.endsWith(".md") || f.endsWith("llms.txt") || f.endsWith("llms-full.txt"));
    for (const file of docFiles) {
        const text = readFileSync(file, "utf8");
        for (const match of text.matchAll(/\]\(([^)\s]+)\)/g)) {
            const href = match[1];
            const target = resolveLandingTarget(file, href);
            if (!landingFileExists(target)) {
                broken.push(`${relative(ROOT, file)} -> ${href}`);
            }
        }
        for (const match of text.matchAll(/https:\/\/castlemilk\.github\.io\/micropod\/[^\s)`"'>]+/g)) {
            const url = match[0].replace(/[.,;:]+$/, "");
            const target = resolveLandingTarget(file, url);
            if (!landingFileExists(target)) {
                broken.push(`${relative(ROOT, file)} -> ${url}`);
            }
        }
    }

    assert.deepEqual(broken, [], `broken internal landing links:\n${broken.join("\n")}`);
});

test("mcp-tools.json is versioned, annotated, and matches MCPToolCatalog.swift with zero drift", () => {
    const catalogSwift = readFileSync(join(ROOT, "Sources/MicropodMCP/MCPToolCatalog.swift"), "utf8");
    const swiftTools = [...catalogSwift.matchAll(/MCPTool\(\s*name:\s*"([^"]+)"/g)].map((m) => m[1]).sort();
    assert.ok(swiftTools.length >= 80, `expected >= 80 tools in MCPToolCatalog.swift, got ${swiftTools.length}`);

    const manifest = JSON.parse(readFileSync(join(LANDING, "api/mcp-tools.json"), "utf8"));
    assert.equal(typeof manifest.schemaVersion, "string");
    assert.match(manifest.micropodVersion, /^\d+\.\d+\.\d+/);
    assert.equal(manifest.protocolVersion, "2025-03-26");
    assert.ok(Array.isArray(manifest.tools), "mcp-tools.json must expose a tools array");
    assert.equal(manifest.toolCount, manifest.tools.length);

    const jsonTools = manifest.tools.map((t) => t.name).sort();
    assert.deepEqual(jsonTools, swiftTools, "landing/api/mcp-tools.json drifted from MCPToolCatalog.swift");

    let readOnlyCount = 0;
    let destructiveCount = 0;
    for (const tool of manifest.tools) {
        assert.ok(tool.annotations, `${tool.name}: missing annotations`);
        assert.equal(typeof tool.annotations.readOnlyHint, "boolean", `${tool.name}: readOnlyHint`);
        assert.equal(typeof tool.annotations.destructiveHint, "boolean", `${tool.name}: destructiveHint`);
        assert.equal(typeof tool.annotations.idempotentHint, "boolean", `${tool.name}: idempotentHint`);
        assert.equal(typeof tool.annotations.openWorldHint, "boolean", `${tool.name}: openWorldHint`);
        assert.ok(
            !(tool.annotations.readOnlyHint && tool.annotations.destructiveHint),
            `${tool.name}: cannot be both readOnlyHint and destructiveHint`,
        );
        if (tool.annotations.readOnlyHint) readOnlyCount++;
        if (tool.annotations.destructiveHint) destructiveCount++;
    }
    assert.equal(manifest.readOnlyToolCount, readOnlyCount);
    assert.equal(manifest.destructiveToolCount, destructiveCount);
    assert.ok(readOnlyCount > 0 && destructiveCount > 0);
});

test("landing/api/openapi.json covers all REST routes and valid Connect specs", () => {
    const routes = JSON.parse(readFileSync(join(LANDING, "api/rest-routes.json"), "utf8"));
    const spec = JSON.parse(readFileSync(join(LANDING, "api/openapi.json"), "utf8"));
    assert.equal(spec.openapi, "3.1.0");
    assert.match(spec.info.version, /^\d+\.\d+\.\d+/);
    for (const route of routes) {
        const pathObj = spec.paths[route.path];
        assert.ok(pathObj, `openapi.json missing path ${route.path}`);
        assert.ok(pathObj[route.method.toLowerCase()], `openapi.json missing ${route.method} ${route.path}`);
    }
    assert.ok(Array.isArray(spec["x-connect-openapi-specs"]) && spec["x-connect-openapi-specs"].length >= 12);
    for (const relSpec of spec["x-connect-openapi-specs"]) {
        assert.ok(existsSync(resolve(join(LANDING, "api"), relSpec)), `missing Connect spec ${relSpec}`);
    }
});

test("getting-started guides pin DMG download URL to qualified stable release", () => {
    const appcast = readFileSync(join(LANDING, "appcast.xml"), "utf8");
    const enclosure = /<enclosure\b[^>]*\burl="([^"]+)"/.exec(appcast)?.[1];
    assert.ok(enclosure, "appcast.xml must declare a top stable enclosure URL");

    for (const rel of ["docs/getting-started.md", "landing/docs/getting-started.md"]) {
        const text = readFileSync(join(ROOT, rel), "utf8");
        assert.doesNotMatch(text, /releases\/latest\/download\/Micropod\.dmg/, `${rel} must not use unpinned latest DMG URL`);
        assert.ok(text.includes(enclosure), `${rel} must reference qualified stable DMG URL ${enclosure}`);
    }
});
