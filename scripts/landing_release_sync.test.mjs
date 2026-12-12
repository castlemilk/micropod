// Parity guard for #106: landing downloads, hero version badge, JSON-LD
// SoftwareApplication metadata, and getting-started install examples must stay
// aligned with the top installable stable release in landing/appcast.xml.
//
//   node --test scripts/landing_release_sync.test.mjs
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = fileURLToPath(new URL("..", import.meta.url));

function topInstallableAppcastItem(xml) {
    const items = [...xml.matchAll(/<item>([\s\S]*?)<\/item>/g)].map((m) => m[1]);
    for (const item of items) {
        const enclosure = /<enclosure\b[^>]*\burl="([^"]+)"/.exec(item);
        if (!enclosure) continue;
        const version = /<sparkle:shortVersionString>([^<]+)<\/sparkle:shortVersionString>/.exec(item)?.[1]?.trim();
        assert.ok(version, "top installable appcast item must declare sparkle:shortVersionString");
        return { version, enclosureURL: enclosure[1] };
    }
    assert.fail("landing/appcast.xml has no installable <item> with an <enclosure>");
}

test("landing/index.html, JSON-LD, and getting-started.md align with top stable appcast release", () => {
    const appcast = readFileSync(join(ROOT, "landing/appcast.xml"), "utf8");
    const { version, enclosureURL } = topInstallableAppcastItem(appcast);
    const expectedTag = `v${version}`;
    const expectedTagURL = `https://github.com/castlemilk/micropod/releases/tag/${expectedTag}`;

    const indexHTML = readFileSync(join(ROOT, "landing/index.html"), "utf8");

    // No generic /releases/latest/download/Micropod.dmg CTA that could route
    // visitors to an unqualified or failed release.
    assert.doesNotMatch(
        indexHTML,
        /releases\/latest\/download\/Micropod\.dmg/,
        "landing/index.html must pin Micropod.dmg downloads to the qualified stable release URL",
    );

    const dmgLinks = [...indexHTML.matchAll(/href="(https:\/\/github\.com\/castlemilk\/micropod\/releases\/[^"]*Micropod\.dmg)"/g)]
        .map((m) => m[1]);
    assert.ok(dmgLinks.length >= 1, "landing/index.html must include at least one Micropod.dmg CTA");
    for (const href of dmgLinks) {
        assert.equal(href, enclosureURL, `download CTA ${href} must match appcast enclosure ${enclosureURL}`);
    }

    // Hero badge must announce and link to the exact qualified stable release tag.
    assert.match(
        indexHTML,
        new RegExp(`<p class="hero-meta"><a href="${expectedTagURL.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}"[^>]*>${expectedTag}</a>`),
        `hero badge must match ${expectedTag} -> ${expectedTagURL}`,
    );

    // JSON-LD SoftwareApplication metadata must match visible release & platform claims.
    const ldMatch = /<script type="application\/ld\+json">([\s\S]*?)<\/script>/.exec(indexHTML);
    assert.ok(ldMatch, "landing/index.html must declare SoftwareApplication JSON-LD");
    const ld = JSON.parse(ldMatch[1]);
    assert.equal(ld["@type"], "SoftwareApplication");
    assert.equal(ld.softwareVersion, version);
    assert.equal(ld.downloadUrl, enclosureURL);
    assert.equal(ld.releaseNotes, expectedTagURL);
    assert.match(ld.operatingSystem, /macOS 26/);
    assert.match(ld.processorRequirements, /Apple Silicon/i);

    // Getting-started pinned-version example stays aligned with the stable release.
    const gettingStarted = readFileSync(join(ROOT, "landing/docs/getting-started.md"), "utf8");
    const pinnedExample = /--version\s+(\d+\.\d+\.\d+)/.exec(gettingStarted);
    assert.ok(pinnedExample, "landing/docs/getting-started.md must include a --version example");
    assert.equal(pinnedExample[1], version);

    // Qualified release record for the advertised stable tag agrees when present.
    const recordPath = join(ROOT, "docs/qualified-releases", `${expectedTag}.json`);
    if (existsSync(recordPath)) {
        const record = JSON.parse(readFileSync(recordPath, "utf8"));
        assert.equal(record.tag, expectedTag);
    }
});
