// Shared change-classification inputs for scripts/ci_changes.mjs and
// scripts/swift_targets.mjs. Kept free of CLI/import.meta code so static path
// scanners traversing .githooks/pre-push -> swift_targets.mjs stay exact.

// Changes here run everything: they decide what runs.
export const CONTROL = [".github/", "scripts/ci_changes.mjs", "scripts/ci_inputs.mjs", "scripts/ci_record_check.mjs"];

// Paths no Swift build or test reads, except the SWIFT_READS beneath them.
// scripts/ci_changes.test.mjs fails if Sources/, Tests/ or Package.swift
// name a file under these that SWIFT_READS does not cover.
export const SWIFT_UNREAD = [
    ".agents/", "docs/", "landing/", "blog/", "web/", "vmm/", "guest/", "dockercli/",
    "sdk/go/", "sdk/ts/", "bench/", "Casks/", "README.md", "AGENTS.md", "CLAUDE.md",
];
export const SWIFT_READS = ["docs/contracts/", "guest/runner/testdata/"];

export const within = (path, prefixes) => prefixes.some((p) => (p.endsWith("/") ? path.startsWith(p) : path === p));
