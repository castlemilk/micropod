#!/usr/bin/env node
// Writes the reviewed record (docs/qualified-releases/vX.Y.Z.json) that
// publication reads, from a qualified draft: its GitHub release metadata, the
// qualification run that built it and the downloaded assets. It never
// creates, uploads or changes a release; the record still needs review and a
// commit on master before `release.yml` publication_version uses it.
//
//   node scripts/write_qualified_record.mjs --release release.json --run run.json \
//     --assets <dir> --policy workload-preserving-candidate [--evidence docs/...json] [--output path]
import { createHash } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";
import { join, relative, resolve } from "node:path";
import { pathToFileURL, fileURLToPath } from "node:url";
import {
    frozenRuntimeComponents, publicationOptions, qualificationSource, updaterPolicy, validateMetadata, verifyAssets,
} from "./verify_qualified_release.mjs";

const repository = resolve(fileURLToPath(new URL("..", import.meta.url)));
export const policies = ["informational", "workload-preserving-candidate", "workload-preserving-v1", "hvf-v1"];
const workloadPolicies = new Set(["workload-preserving-candidate", "workload-preserving-v1", "hvf-v1"]);
const evidenceKey = { "workload-preserving-v1": "continuityAcceptance", "hvf-v1": "hvfQualification" };

/// The feed a policy publishes to.
export function channelOf(policy) {
    return policy === "workload-preserving-candidate" ? "qualification" : "stable";
}

/// The DMG's EdDSA signature as the qualification build wrote it into the
/// draft's qualification-appcast.xml, for this version's item only.
export function appcastSignature(xml, version) {
    const items = xml.match(/<item>[\s\S]*?<\/item>/g) ?? [];
    const mine = items.filter((item) =>
        new RegExp(`<sparkle:version>${version.replaceAll(".", "\\.")}</sparkle:version>`).test(item));
    if (mine.length !== 1) throw new Error(`qualification-appcast.xml has ${mine.length} items for ${version}`);
    const signatures = [...mine[0].matchAll(/sparkle:edSignature="([^"]+)"/g)].map((match) => match[1]);
    if (signatures.length !== 1) throw new Error(`qualification-appcast.xml's ${version} item has no single signature`);
    return signatures[0];
}

const VERSION_TAG = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/;

/// What a release.yml dispatch was for, as { mode: "qualification" |
/// "publication", version }: its run-name ("Qualify vX.Y.Z", "Publish
/// vX.Y.Z"), or for a run from before release.yml had one, what
/// release_record.sh read from its publication-inputs job's log
/// (run.dispatch). null when neither says.
export function dispatchOf(run) {
    const title = /^(Qualify|Publish) (\S+)$/.exec(run.display_title ?? "");
    if (title && VERSION_TAG.test(title[2])) {
        return { mode: title[1] === "Qualify" ? "qualification" : "publication", version: title[2] };
    }
    const given = run.dispatch;
    if (given && (given.mode === "qualification" || given.mode === "publication") && VERSION_TAG.test(given.version ?? "")) {
        return { mode: given.mode, version: given.version };
    }
    return null;
}

/// The dispatch inputs a release.yml run's publication-inputs job log shows
/// (its step env: "  QUALIFICATION: vX.Y.Z", "  PUBLICATION: "), as
/// dispatchOf's { mode, version }, for runs from before release.yml's
/// run-name. null unless exactly one of the two names a version.
export function dispatchFromLog(text) {
    const value = (name) => [...new Set([...text.replace(/\x1b\[[0-9;]*m/g, "")
        .matchAll(new RegExp(`^\\S+ +${name}: *(\\S*) *$`, "gm"))].map((match) => match[1]))];
    const [qualification, publication] = [value("QUALIFICATION"), value("PUBLICATION")];
    const named = (values) => values.length === 1 && VERSION_TAG.test(values[0]);
    const empty = (values) => values.length === 1 && values[0] === "";
    if (named(qualification) && empty(publication)) return { mode: "qualification", version: qualification[0] };
    if (named(publication) && empty(qualification)) return { mode: "publication", version: publication[0] };
    return null;
}

function sha256(path) {
    return createHash("sha256").update(readFileSync(path)).digest("hex");
}

/// Everything the record pins, checked against the bytes in `directory`.
/// Verifying the DMG's signature with the pinned release key is left to
/// verifyAssets (the caller runs it), so tests can use unsigned fixtures.
export function buildRecord({ release, run, directory, policy, evidencePath, root = repository, policyFile }) {
    if (!policies.includes(policy)) throw new Error(`unknown policy ${policy}; choose ${policies.join(", ")}`);
    const tag = release.tag_name;
    if (!/^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/.test(tag ?? "")) throw new Error(`invalid tag ${tag}`);
    const version = tag.slice(1);
    if (release.prerelease !== false) throw new Error(`${tag} is a prerelease`);
    const names = release.assets.map((asset) => asset.name);
    if (!names.includes("qualification-source.txt")) {
        throw new Error(`${tag} is not a qualified draft (no qualification-source.txt): a tag build reaches no feed`);
    }
    const { source, gateSecurityFloor } = qualificationSource(readFileSync(join(directory, "qualification-source.txt"), "utf8"));
    if (gateSecurityFloor !== null) throw new Error(`${tag} was built for the VM gate (security floor); it is never published`);
    if (release.target_commitish !== source) throw new Error(`${tag} targets ${release.target_commitish}, not its source ${source}`);
    if (run.head_sha !== source || run.event !== "workflow_dispatch" || run.path !== ".github/workflows/release.yml" ||
        run.status !== "completed" || run.conclusion !== "success") {
        throw new Error(`run ${run.id} is not the successful release.yml qualification of ${source}`);
    }
    const dispatch = dispatchOf(run);
    if (dispatch?.mode !== "qualification" || dispatch.version !== tag) {
        throw new Error(`run ${run.id} is not the qualification of ${tag}: it was dispatched for ${
            dispatch ? `${dispatch.mode} of ${dispatch.version}` : "nothing it names"}`);
    }
    const assets = {};
    for (const asset of [...release.assets].sort((a, b) => a.name.localeCompare(b.name))) {
        if (asset.state !== "uploaded" || !/^sha256:[0-9a-f]{64}$/.test(asset.digest ?? "")) {
            throw new Error(`asset ${asset.name} has no uploaded SHA-256 digest`);
        }
        const path = join(directory, asset.name);
        const digest = sha256(path);
        if (`sha256:${digest}` !== asset.digest || readFileSync(path).length !== asset.size) {
            throw new Error(`downloaded ${asset.name} is not the release's asset`);
        }
        assets[asset.name] = { id: asset.id, size: asset.size, sha256: digest };
    }
    for (const required of ["Micropod.dmg", "Micropod.dmg.sha256", `Micropod.${version}.tgz`, "qualification-appcast.xml"]) {
        if (!assets[required]) throw new Error(`${tag} is missing ${required}`);
    }
    const sparkleSignature = appcastSignature(readFileSync(join(directory, "qualification-appcast.xml"), "utf8"), version);
    if (assets["release-manifest.json"]) {
        const manifest = JSON.parse(readFileSync(join(directory, "release-manifest.json"), "utf8"));
        if (manifest.version !== version || manifest.sourceRevision !== source) {
            throw new Error("release-manifest.json names another release");
        }
        const dmg = manifest.artifacts?.dmg;
        if (dmg && (dmg.edSignature !== sparkleSignature || dmg.size !== assets["Micropod.dmg"].size ||
            dmg.sha256 !== assets["Micropod.dmg"].sha256)) {
            throw new Error("release-manifest.json and qualification-appcast.xml disagree about the DMG");
        }
    }
    const record = { policy, tag, source, releaseID: release.id, qualificationRun: run.id };
    if (workloadPolicies.has(policy)) {
        const updater = updaterPolicy(policyFile);
        record.workloadProtocol = updater.workloadProtocol;
        record.minimumUpdaterVersion = updater.minimumUpdateVersion;
    }
    record.sparkleSignature = sparkleSignature;
    record.assets = assets;
    const components = frozenRuntimeComponents(join(directory, `Micropod.${version}.tgz`), tag);
    if (components !== null) record.runtimeComponentsSecurityFloor = components.securityFloor ?? null;
    const key = evidenceKey[policy];
    if (key) {
        if (!evidencePath) throw new Error(`${policy} publishes to stable only with evidence (--evidence)`);
        const path = relative(root, resolve(root, evidencePath));
        record[key] = { path, sha256: sha256(join(root, path)) };
    } else if (evidencePath) {
        throw new Error(`${policy} takes no evidence`);
    }
    // The publisher's own checks, short of the release key signature.
    validateMetadata(release, record);
    publicationOptions(record, channelOf(policy), root);
    return record;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
    try {
        const args = process.argv.slice(2);
        const value = (flag) => {
            const index = args.indexOf(flag);
            return index >= 0 && args[index + 1] && !args[index + 1].startsWith("--") ? args[index + 1] : undefined;
        };
        const [releasePath, runPath, directory, policy] = ["--release", "--run", "--assets", "--policy"].map(value);
        if (!releasePath || !runPath || !directory || !policy) {
            throw new Error("usage: --release release.json --run run.json --assets dir --policy P [--evidence path] [--output path]");
        }
        const release = JSON.parse(readFileSync(releasePath, "utf8"));
        const record = buildRecord({
            release, run: JSON.parse(readFileSync(runPath, "utf8")), directory, policy, evidencePath: value("--evidence"),
        });
        verifyAssets(record, directory);
        const output = value("--output") ?? join(repository, "docs/qualified-releases", `${record.tag}.json`);
        writeFileSync(output, JSON.stringify(record, null, 2) + "\n");
        console.log(`wrote ${output}: ${record.tag} ${record.policy} -> ${channelOf(record.policy)} feed`);
    } catch (error) { console.error(error.message); process.exitCode = 1; }
}
