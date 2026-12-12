#!/usr/bin/env node
// Conservative dependency-aware Swift test target selector shared between
// .githooks/pre-push and CI change classification (scripts/ci_changes.mjs).
//
// Reads a Package.swift manifest and a list of changed repository paths:
//   - Non-Swift changes (everything under SWIFT_UNREAD except SWIFT_READS)
//     skip both `swift build` and `swift test`.
//   - Manifest, lockfile, signing, selector, shared excluded test fixtures,
//     SWIFT_READS inputs, or unmapped Swift-relevant paths fail closed to the
//     full test suite.
//   - Source/test edits under known targets expand through Package.swift's
//     transitive reverse target dependency graph (plus runtime executable
//     fixture edges) to every affected .testTarget.
//
// CLI usage (reads newline-separated changed paths on stdin):
//   node scripts/swift_targets.mjs --package Package.swift
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import { CONTROL, SWIFT_READS, SWIFT_UNREAD, within } from "./ci_changes.mjs";

// Integration tests spawn built binaries from .build/debug/ without declaring
// SwiftPM compile-time dependencies on those executable targets.
const RUNTIME_FIXTURE_DEPENDENTS = {
    MicropodAPI: ["MicropodIntegrationTests"],
    MicropodCLI: ["MicropodIntegrationTests"],
    MicropodDockerShim: ["MicropodIntegrationTests"],
    MicropodMCP: ["MicropodIntegrationTests"],
    MicropodSharedFSDaemon: ["MicropodIntegrationTests"],
};

const FULL_SUITE_PREFIXES = [
    ...CONTROL,
    ...SWIFT_READS,
    "Package.swift",
    "Package.resolved",
    "signing/",
    ".githooks/pre-push",
    "scripts/swift_targets.mjs",
];

function stripSwiftComments(source) {
    let out = "";
    for (let i = 0; i < source.length;) {
        const c = source[i];
        if (c === '"') {
            out += c;
            i++;
            while (i < source.length && source[i] !== '"') {
                if (source[i] === "\\") {
                    out += source.slice(i, i + 2);
                    i += 2;
                } else {
                    out += source[i++];
                }
            }
            if (i < source.length) out += source[i++];
        } else if (source.startsWith("//", i)) {
            while (i < source.length && source[i] !== "\n") i++;
        } else if (source.startsWith("/*", i)) {
            const end = source.indexOf("*/", i + 2);
            i = end < 0 ? source.length : end + 2;
        } else {
            out += c;
            i++;
        }
    }
    return out;
}

function findMatchingClose(text, openIndex, openChar, closeChar) {
    let depth = 0;
    for (let i = openIndex; i < text.length; i++) {
        const c = text[i];
        if (c === '"') {
            i++;
            while (i < text.length && text[i] !== '"') {
                if (text[i] === "\\") i++;
                i++;
            }
            continue;
        }
        if (c === openChar) depth++;
        else if (c === closeChar && --depth === 0) return i;
    }
    return -1;
}

function extractStringArray(block, field) {
    const match = new RegExp(`\\b${field}\\s*:\\s*\\[`).exec(block);
    if (!match) return [];
    const open = match.index + match[0].length - 1;
    const close = findMatchingClose(block, open, "[", "]");
    if (close < 0) return [];
    const inner = block.slice(open + 1, close);
    const items = [];
    for (let i = 0; i < inner.length;) {
        const c = inner[i];
        if (/\s|,/.test(c)) {
            i++;
        } else if (c === '"') {
            let j = i + 1;
            let value = "";
            while (j < inner.length && inner[j] !== '"') {
                if (inner[j] === "\\") {
                    value += inner[j + 1] ?? "";
                    j += 2;
                } else {
                    value += inner[j++];
                }
            }
            items.push(value);
            i = j + 1;
        } else if (c === "." && inner.slice(i).startsWith(".product(")) {
            const callOpen = inner.indexOf("(", i);
            const callClose = findMatchingClose(inner, callOpen, "(", ")");
            i = callClose < 0 ? inner.length : callClose + 1;
        } else if (c === "." && inner.slice(i).startsWith(".target(")) {
            const callOpen = inner.indexOf("(", i);
            const callClose = findMatchingClose(inner, callOpen, "(", ")");
            const callText = callClose < 0 ? inner.slice(callOpen) : inner.slice(callOpen, callClose + 1);
            const nameMatch = /\bname\s*:\s*"([^"]+)"/.exec(callText);
            if (nameMatch) items.push(nameMatch[1]);
            i = callClose < 0 ? inner.length : callClose + 1;
        } else {
            i++;
        }
    }
    return items;
}

export function parsePackageTargets(packageSource) {
    const clean = stripSwiftComments(packageSource);
    const targets = [];
    const pattern = /\.(target|executableTarget|testTarget)\s*\(/g;
    for (const match of clean.matchAll(pattern)) {
        const kind = match[1];
        const open = match.index + match[0].length - 1;
        const close = findMatchingClose(clean, open, "(", ")");
        if (close < 0) continue;
        const block = clean.slice(open + 1, close);
        const nameMatch = /\bname\s*:\s*"([^"]+)"/.exec(block);
        if (!nameMatch) continue;
        const name = nameMatch[1];
        const pathMatch = /\bpath\s*:\s*"([^"]+)"/.exec(block);
        const defaultRoot = kind === "testTarget" ? "Tests" : "Sources";
        const rawPath = (pathMatch ? pathMatch[1] : `${defaultRoot}/${name}`).replace(/\/+$/, "");
        targets.push({
            name,
            kind,
            path: rawPath,
            dependencies: extractStringArray(block, "dependencies"),
            exclude: extractStringArray(block, "exclude"),
        });
    }
    return targets;
}

export function selectSwiftTests(changedPaths, packageSource) {
    const normalized = [...new Set(changedPaths.map((p) => p.trim().replace(/^\.\//, "")).filter(Boolean))];
    const targets = parsePackageTargets(packageSource);
    const allTestTargets = targets.filter((t) => t.kind === "testTarget").map((t) => t.name).sort();
    if (!targets.length || !allTestTargets.length) {
        return { needsBuild: true, full: true, targets: allTestTargets, reason: "could not parse targets from Package.swift" };
    }
    if (normalized.length === 0) {
        return { needsBuild: false, full: false, targets: [], reason: "no files changed" };
    }

    const swiftRelevant = normalized.filter((p) => !within(p, SWIFT_UNREAD) || within(p, SWIFT_READS));
    if (swiftRelevant.length === 0) {
        return { needsBuild: false, full: false, targets: [], reason: "no Swift build or test input changed" };
    }

    const fullTrigger = swiftRelevant.find((p) => within(p, FULL_SUITE_PREFIXES));
    if (fullTrigger) {
        return { needsBuild: true, full: true, targets: allTestTargets, reason: `full suite trigger: ${fullTrigger}` };
    }

    const targetByName = new Map(targets.map((t) => [t.name, t]));
    const reverseDeps = new Map(targets.map((t) => [t.name, new Set()]));
    for (const target of targets) {
        for (const dep of target.dependencies) {
            if (reverseDeps.has(dep)) reverseDeps.get(dep).add(target.name);
        }
    }
    for (const [source, dependents] of Object.entries(RUNTIME_FIXTURE_DEPENDENTS)) {
        if (!reverseDeps.has(source)) continue;
        for (const dependent of dependents) {
            if (targetByName.has(dependent)) reverseDeps.get(source).add(dependent);
        }
    }

    // Match longest path first so nested paths resolve accurately.
    const byPathLength = [...targets].sort((a, b) => b.path.length - a.path.length);
    const touched = new Set();
    for (const file of swiftRelevant) {
        const owner = byPathLength.find((t) => file === t.path || file.startsWith(`${t.path}/`));
        if (!owner) {
            return { needsBuild: true, full: true, targets: allTestTargets, reason: `unmapped Swift input: ${file}` };
        }
        // Excluded directories inside a test target (e.g. Support/mock-container)
        // are shared fixtures across multiple test targets: fail closed to full.
        if (owner.kind === "testTarget" && owner.exclude.length > 0) {
            const rel = file.slice(owner.path.length + 1);
            if (owner.exclude.some((ex) => rel === ex || rel.startsWith(`${ex}/`))) {
                return { needsBuild: true, full: true, targets: allTestTargets, reason: `shared test fixture changed: ${file}` };
            }
        }
        touched.add(owner.name);
    }

    const affected = new Set();
    const queue = [...touched];
    while (queue.length > 0) {
        const current = queue.shift();
        if (affected.has(current)) continue;
        affected.add(current);
        for (const dependent of reverseDeps.get(current) ?? []) {
            if (!affected.has(dependent)) queue.push(dependent);
        }
    }

    const selected = [...affected]
        .filter((name) => targetByName.get(name)?.kind === "testTarget")
        .sort();
    return {
        needsBuild: true,
        full: false,
        targets: selected,
        reason: `affected targets from ${[...touched].sort().join(", ")}`,
    };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
    const pkgIndex = process.argv.indexOf("--package");
    const pkgPath = pkgIndex >= 0 ? process.argv[pkgIndex + 1] : "Package.swift";
    const packageSource = readFileSync(pkgPath, "utf8");
    const stdin = readFileSync(0, "utf8");
    const changed = stdin.split(/\r?\n/).filter(Boolean);
    const decision = selectSwiftTests(changed, packageSource);
    const mode = !decision.needsBuild ? "skip" : decision.full ? "full" : decision.targets.length > 0 ? "filter" : "build-only";
    process.stdout.write(`MODE=${mode}\nTARGETS=${decision.targets.join("|")}\nREASON=${decision.reason}\n`);
}
