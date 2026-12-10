import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, "../..");
const OUT_DIR = join(ROOT, "landing/diagrams");
mkdirSync(OUT_DIR, { recursive: true });

// Micropod Cobalt/Graphite customized brand skin (WCAG AA >= 4.5:1 for all text roles)
const SKIN = {
  paper: "#f9fafc",
  paper2: "#f1f4f8",
  ink: "#1b1f2e",
  muted: "#4a5568",
  soft: "#546076",
  rule: "rgba(27,31,46,0.12)",
  ruleSolid: "#c4cbd8",
  accent: "#1d5fe0",
  accentTint: "rgba(29,95,224,0.07)",
  link: "#0f766e",
  ink02: "rgba(27,31,46,0.025)",
  ink06: "rgba(27,31,46,0.06)",
  ink10: "rgba(27,31,46,0.12)",
  ink22: "rgba(27,31,46,0.24)",
  fontTitle: "'Familjen Grotesk', -apple-system, BlinkMacSystemFont, sans-serif",
  fontSans: "'IBM Plex Sans', -apple-system, BlinkMacSystemFont, sans-serif",
  fontMono: "'JetBrains Mono', ui-monospace, SFMono-Regular, monospace",
};

function defs(prefix) {
  return `  <defs>
    <marker id="${prefix}-arrow" markerWidth="8" markerHeight="6" refX="7" refY="3" orient="auto">
      <polygon points="0 0, 8 3, 0 6" fill="${SKIN.muted}"/>
    </marker>
    <marker id="${prefix}-arrow-accent" markerWidth="8" markerHeight="6" refX="7" refY="3" orient="auto">
      <polygon points="0 0, 8 3, 0 6" fill="${SKIN.accent}"/>
    </marker>
    <marker id="${prefix}-arrow-link" markerWidth="8" markerHeight="6" refX="7" refY="3" orient="auto">
      <polygon points="0 0, 8 3, 0 6" fill="${SKIN.link}"/>
    </marker>
    <marker id="${prefix}-arrow-open" markerWidth="8" markerHeight="6" refX="7" refY="3" orient="auto">
      <polyline points="0 0, 8 3, 0 6" fill="none" stroke="${SKIN.muted}" stroke-width="1.2"/>
    </marker>
  </defs>`;
}

function zone(x, y, w, h, label) {
  const labelW = Math.ceil((label.length * 4.8 + 16) / 4) * 4;
  const lx = x + 12;
  return `  <rect x="${x}" y="${y}" width="${w}" height="${h}" rx="8" fill="${SKIN.ink02}" stroke="${SKIN.ink10}" stroke-width="0.8"/>
  <rect x="${lx}" y="${y + 4}" width="${labelW}" height="12" rx="2" fill="${SKIN.paper}"/>
  <text x="${lx + labelW / 2}" y="${y + 13}" fill="${SKIN.soft}" font-size="7" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.14em">${label}</text>`;
}

function nodeBox(x, y, w, h, tag, title, sub, opts = {}) {
  const focal = Boolean(opts.focal);
  const store = Boolean(opts.store);
  const stroke = focal ? SKIN.accent : store ? SKIN.link : SKIN.ink22;
  const fill = focal ? SKIN.accentTint : store ? "rgba(15,118,110,0.05)" : SKIN.paper;
  const tagStroke = focal ? "rgba(29,95,224,0.45)" : store ? "rgba(15,118,110,0.45)" : "rgba(27,31,46,0.28)";
  const tagText = focal ? SKIN.accent : store ? SKIN.link : SKIN.soft;
  const tagW = Math.ceil((tag.length * 4.8 + 12) / 4) * 4;
  const cx = x + w / 2;
  const cy = y + h / 2;
  return `  <rect x="${x}" y="${y}" width="${w}" height="${h}" rx="6" fill="${SKIN.paper}"/>
  <rect x="${x}" y="${y}" width="${w}" height="${h}" rx="6" fill="${fill}" stroke="${stroke}" stroke-width="${focal ? 1.4 : 1}"/>
  <rect x="${x + 8}" y="${y + 8}" width="${tagW}" height="12" rx="2" fill="transparent" stroke="${tagStroke}" stroke-width="0.8"/>
  <text x="${x + 8 + tagW / 2}" y="${y + 17}" fill="${tagText}" font-size="7" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.08em">${tag}</text>
  <text x="${cx}" y="${cy + 4}" fill="${SKIN.ink}" font-size="12" font-weight="600" font-family="${SKIN.fontSans}" text-anchor="middle">${title}</text>
  <text x="${cx}" y="${cy + 20}" fill="${SKIN.muted}" font-size="9" font-family="${SKIN.fontMono}" text-anchor="middle">${sub}</text>`;
}

function hArrow(prefix, x1, x2, y, label, opts = {}) {
  const role = opts.role || "muted";
  const color = role === "accent" ? SKIN.accent : role === "link" ? SKIN.link : SKIN.muted;
  const marker =
    opts.open
      ? `url(#${prefix}-arrow-open)`
      : role === "accent"
        ? `url(#${prefix}-arrow-accent)`
        : role === "link"
          ? `url(#${prefix}-arrow-link)`
          : `url(#${prefix}-arrow)`;
  const dash = opts.dashed ? ' stroke-dasharray="5,4"' : "";
  const sw = opts.dashed ? "1" : "1.2";
  const mid = Math.round(((x1 + x2) / 2) / 4) * 4;
  const lw = Math.ceil((label.length * 5.2 + 12) / 4) * 4;
  const labelY = opts.below ? y + 8 : y - 20;
  const textY = labelY + 9;
  return `  <line x1="${x1}" y1="${y}" x2="${x2}" y2="${y}" stroke="${color}" stroke-width="${sw}"${dash} marker-end="${marker}"/>
  <rect x="${mid - lw / 2}" y="${labelY}" width="${lw}" height="12" rx="2" fill="${SKIN.paper}"/>
  <text x="${mid}" y="${textY}" fill="${role === "accent" ? SKIN.accent : SKIN.soft}" font-size="8" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.06em">${label}</text>`;
}

function vArrow(prefix, x, y1, y2, label, opts = {}) {
  const role = opts.role || "muted";
  const color = role === "accent" ? SKIN.accent : role === "link" ? SKIN.link : SKIN.muted;
  const marker =
    opts.open
      ? `url(#${prefix}-arrow-open)`
      : role === "accent"
        ? `url(#${prefix}-arrow-accent)`
        : role === "link"
          ? `url(#${prefix}-arrow-link)`
          : `url(#${prefix}-arrow)`;
  const dash = opts.dashed ? ' stroke-dasharray="5,4"' : "";
  const sw = opts.dashed ? "1" : "1.2";
  const midY = Math.round(((y1 + y2) / 2) / 4) * 4;
  const lw = Math.ceil((label.length * 5.2 + 12) / 4) * 4;
  const side = opts.left ? x - 8 - lw : x + 8;
  return `  <line x1="${x}" y1="${y1}" x2="${x}" y2="${y2}" stroke="${color}" stroke-width="${sw}"${dash} marker-end="${marker}"/>
  <rect x="${side}" y="${midY - 6}" width="${lw}" height="12" rx="2" fill="${SKIN.paper}"/>
  <text x="${side + lw / 2}" y="${midY + 3}" fill="${role === "accent" ? SKIN.accent : SKIN.soft}" font-size="8" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.06em">${label}</text>`;
}

function legendStrip(w, y, items) {
  const cols = items.map((item, idx) => {
    const x = 112 + idx * 196;
    if (item.kind === "focal") {
      return `  <rect x="${x}" y="${y}" width="16" height="12" rx="3" fill="${SKIN.accentTint}" stroke="${SKIN.accent}" stroke-width="1.2"/>
  <text x="${x + 24}" y="${y + 9}" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}">${item.label}</text>`;
    }
    if (item.kind === "store") {
      return `  <rect x="${x}" y="${y}" width="16" height="12" rx="3" fill="rgba(15,118,110,0.05)" stroke="${SKIN.link}" stroke-width="1"/>
  <text x="${x + 24}" y="${y + 9}" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}">${item.label}</text>`;
    }
    if (item.kind === "dashed") {
      return `  <line x1="${x}" y1="${y + 6}" x2="${x + 20}" y2="${y + 6}" stroke="${SKIN.muted}" stroke-width="1" stroke-dasharray="4,3"/>
  <text x="${x + 28}" y="${y + 9}" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}">${item.label}</text>`;
    }
    if (item.kind === "accent-line") {
      return `  <line x1="${x}" y1="${y + 6}" x2="${x + 20}" y2="${y + 6}" stroke="${SKIN.accent}" stroke-width="1.4"/>
  <text x="${x + 28}" y="${y + 9}" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}">${item.label}</text>`;
    }
    return `  <line x1="${x}" y1="${y + 6}" x2="${x + 20}" y2="${y + 6}" stroke="${SKIN.link}" stroke-width="1.2"/>
  <text x="${x + 28}" y="${y + 9}" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}">${item.label}</text>`;
  });
  return `  <line x1="28" y1="${y - 12}" x2="${w - 28}" y2="${y - 12}" stroke="${SKIN.ink10}" stroke-width="0.8"/>
  <text x="28" y="${y + 9}" fill="${SKIN.soft}" font-size="8" font-family="${SKIN.fontMono}" letter-spacing="0.14em">LEGEND</text>
${cols.join("\n")}`;
}

function wrapStandaloneHtml({ slug, eyebrow, title, subtitle, viewBoxW, svg }) {
  return `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>${title}</title>
  <link href="https://fonts.googleapis.com/css2?family=Familjen+Grotesk:wght@500;600&family=IBM+Plex+Sans:wght@400;500;600&family=JetBrains+Mono:wght@400;500&display=swap" rel="stylesheet" />
  <style>
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      background: ${SKIN.paper};
      color: ${SKIN.ink};
      font-family: ${SKIN.fontSans};
      padding: 40px 28px;
      line-height: 1.5;
    }
    .sheet { max-width: ${viewBoxW}px; margin: 0 auto; }
    .eyebrow {
      font-family: ${SKIN.fontMono};
      font-size: 11px;
      letter-spacing: 0.14em;
      text-transform: uppercase;
      color: ${SKIN.soft};
      margin-bottom: 6px;
    }
    h1 {
      font-family: ${SKIN.fontTitle};
      font-size: 28px;
      font-weight: 400;
      letter-spacing: -0.01em;
      color: ${SKIN.ink};
      margin-bottom: 6px;
    }
    .sub {
      font-size: 13px;
      color: ${SKIN.muted};
      margin-bottom: 20px;
      max-width: 72ch;
    }
    .diagram-scroll {
      overflow-x: auto;
      border: 1px solid ${SKIN.rule};
      border-radius: 6px;
      background: ${SKIN.paper};
    }
    .diagram-scroll svg {
      display: block;
      width: 100%;
      min-width: ${viewBoxW}px;
      height: auto;
    }
  </style>
</head>
<body>
  <main class="sheet">
    <div class="eyebrow">${eyebrow}</div>
    <h1>${title}</h1>
    <p class="sub">${subtitle}</p>
    <div class="diagram-scroll">
${svg}
    </div>
  </main>
</body>
</html>
`;
}

// ============================================================================
// 1. ARCHITECTURE: Host <-> Rust HVF VMM <-> Linux 7.3.5 Guest Topology
// ============================================================================
const archHvfSvg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 960 476" width="960" height="476" role="img" aria-labelledby="arch-hvf-topology-title arch-hvf-topology-desc">
  <title id="arch-hvf-topology-title">Micropod Host, Rust HVF VMM, and Linux Guest Architecture</title>
  <desc id="arch-hvf-topology-desc">Three-zone system topology showing macOS host surfaces, the Rust Hypervisor.framework virtual machine monitor, and the Linux 7.3.5 guest runtime connected over vsock, VirtioFs, 4-queue VirtioBlk, and TSO4 eth0.</desc>
${defs("hvf")}
  <rect width="100%" height="100%" fill="${SKIN.paper}"/>

  <!-- Zones (painted before arrows and nodes) -->
${zone(28, 28, 224, 376, "MACOS HOST")}
${zone(336, 28, 260, 376, "RUST VMM · HVF")}
${zone(680, 28, 252, 376, "LINUX 7.3.5 GUEST")}

  <!-- Arrows (drawn before nodes; generous 84px channels between zones) -->
${hArrow("hvf", 232, 356, 112, "VSOCK RPC", { role: "link" })}
${hArrow("hvf", 576, 700, 112, "HVC0 + IRQ", { role: "accent" })}
${hArrow("hvf", 232, 356, 224, "KQUEUE", { dashed: true })}
${hArrow("hvf", 576, 700, 224, "1Q VIRTIOFS", { role: "accent" })}
${hArrow("hvf", 232, 356, 336, "VMNET TCP", { role: "link" })}
${hArrow("hvf", 576, 700, 336, "TSO4 + 4Q BLK", { role: "muted" })}
${vArrow("hvf", 804, 152, 184, "CRI", { role: "muted" })}
${vArrow("hvf", 804, 264, 296, "EXT4", { role: "muted" })}

  <!-- Nodes (9 total — on 4px grid) -->
${nodeBox(48, 72, 184, 80, "SWIFT", "CLI, App & 84 MCP", "Connect · Docker sock")}
${nodeBox(48, 184, 184, 80, "HOST FS", "APFS & FSEvents", "clonefile(2) · kqueue", { store: true })}
${nodeBox(48, 296, 184, 80, "NET", "macOS Socket Relay", "11.4 GiB/s pub TCP")}

${nodeBox(356, 72, 220, 80, "VMM CORE", "micropod-vmm (HVF)", "GICv3 · hvc0 · PL031", { focal: true })}
${nodeBox(356, 184, 220, 80, "STORAGE", "VirtioFs 1Q & Vsock", "keep-cache · notify")}
${nodeBox(356, 296, 220, 80, "DATAPATH", "4Q VirtioBlk & eth0", "87.9k IOPS · 7.2 GiB/s")}

${nodeBox(700, 72, 212, 80, "INIT", "mp-hvf-init & Exec", "98.4 ms boot · PSCI")}
${nodeBox(700, 184, 212, 80, "RUNTIME", "containerd 2.2 + BK", "1,000 pods · 7 MiB", { focal: true })}
${nodeBox(700, 296, 212, 80, "VOLUME", "caches.ext4 & CoW", "15 tools · overlayfs", { store: true })}

  <!-- Horizontal bottom legend -->
${legendStrip(960, 440, [
  { kind: "focal", label: "Focal engine core" },
  { kind: "store", label: "APFS / ext4 storage" },
  { kind: "accent-line", label: "Hot paravirt path" },
  { kind: "dashed", label: "Async host notify" },
])}
</svg>`;

// ============================================================================
// 2. LAYER STACK: Five-Layer Isolation & Acceleration Stack
// ============================================================================
const LAYERS = [
  {
    idx: "L5",
    name: "Multi-Tenant Policy & Interfaces",
    sub: "Per-family Docker sockets · scoped tags · 84 MCP tools · Cuttlefish drain",
    focal: false,
  },
  {
    idx: "L4",
    name: "Three Workload Execution Modes",
    sub: "Shared HVF Engine (1,000 pods) · HVF Sandbox (171.7 ms) · micropod vm (154 ms)",
    focal: false,
  },
  {
    idx: "L3",
    name: "Paravirtualised Virtio Plane",
    sub: "VirtioConsole hvc0 (236 exits) · 4Q VirtioBlk · TSO4 eth0 · 1Q VirtioFs · vsock",
    focal: true,
  },
  {
    idx: "L2",
    name: "Rust VMM Core (micropod-vmm)",
    sub: "Coalesced GICv3 · kqueue idle (27.5/s) · PL031 RTC · mincore(2) sparse RAM",
    focal: false,
  },
  {
    idx: "L1",
    name: "Apple Silicon & APFS Primitives",
    sub: "Hypervisor.framework EL1/EL0 · 16 KiB pages · clonefile(2) 10.7 ms CoW fork",
    focal: false,
  },
];

const layersRows = LAYERS.map((layer, i) => {
  const y = 32 + i * 76;
  const fill = layer.focal ? SKIN.accentTint : i % 2 === 0 ? SKIN.paper : SKIN.paper2;
  const stroke = layer.focal ? SKIN.accent : SKIN.ink22;
  const sw = layer.focal ? 1.5 : 1;
  const idxColor = layer.focal ? SKIN.accent : SKIN.soft;
  return `  <rect x="108" y="${y}" width="820" height="64" rx="6" fill="${fill}" stroke="${stroke}" stroke-width="${sw}"/>
  <rect x="124" y="${y + 22}" width="32" height="20" rx="2" fill="${SKIN.paper}" stroke="${layer.focal ? "rgba(29,95,224,0.45)" : SKIN.ink10}" stroke-width="0.8"/>
  <text x="140" y="${y + 35}" fill="${idxColor}" font-size="9" font-weight="600" font-family="${SKIN.fontMono}" text-anchor="middle">${layer.idx}</text>
  <text x="172" y="${y + 37}" fill="${SKIN.ink}" font-size="14" font-weight="600" font-family="${SKIN.fontSans}">${layer.name}</text>
  <text x="912" y="${y + 36}" fill="${SKIN.muted}" font-size="9" font-family="${SKIN.fontMono}" text-anchor="end">${layer.sub}</text>`;
}).join("\n");

const layersStackSvg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 960 472" width="960" height="472" role="img" aria-labelledby="layers-isolation-stack-title layers-isolation-stack-desc">
  <title id="layers-isolation-stack-title">Micropod Five-Layer Virtualisation and Isolation Stack</title>
  <desc id="layers-isolation-stack-desc">Stacked five-layer architecture from Apple Silicon Hypervisor.framework and APFS primitives up through micropod-vmm, the focal Virtio paravirtualisation plane, the three workload modes, and multi-tenant policy.</desc>
${defs("lyr")}
  <rect width="100%" height="100%" fill="${SKIN.paper}"/>

  <!-- Left abstraction axis -->
  <line x1="60" y1="388" x2="60" y2="48" stroke="${SKIN.muted}" stroke-width="1.2" marker-end="url(#lyr-arrow)"/>
  <rect x="20" y="208" width="80" height="16" rx="2" fill="${SKIN.paper}"/>
  <text x="60" y="219" fill="${SKIN.soft}" font-size="7" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.12em">ABSTRACTION</text>

  <!-- Five horizontal layers -->
${layersRows}

  <!-- Horizontal bottom legend -->
${legendStrip(960, 440, [
  { kind: "focal", label: "Focal Virtio speed layer" },
  { kind: "link", label: "One binary serves all 3 modes" },
])}
</svg>`;

// ============================================================================
// 3. SEQUENCE: Virtio-FS Host-Edit Coherence & Cache Invalidation (ALT frame)
// ============================================================================
const X_HOST = 132;
const X_WATCH = 368;
const X_VFS = 604;
const X_GUEST = 836;

function actorBox(cx, tag, name, sub, focal = false) {
  const w = 176;
  const h = 64;
  const x = cx - w / 2;
  const y = 28;
  return nodeBox(x, y, w, h, tag, name, sub, { focal });
}

function lifeline(cx, y1, y2) {
  return `  <line x1="${cx}" y1="${y1}" x2="${cx}" y2="${y2}" stroke="${SKIN.ink22}" stroke-width="1" stroke-dasharray="3,3"/>`;
}

function actBar(cx, y, h) {
  return `  <rect x="${cx - 4}" y="${y}" width="8" height="${h}" fill="${SKIN.ink06}" stroke="${SKIN.muted}" stroke-width="0.8"/>`;
}

const seqVirtiofsSvg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 960 544" width="960" height="544" role="img" aria-labelledby="seq-virtiofs-coherence-title seq-virtiofs-coherence-desc">
  <title id="seq-virtiofs-coherence-title">Coherent Virtio-FS Cache and Host-Edit Invalidation Sequence</title>
  <desc id="seq-virtiofs-coherence-desc">Sequence diagram showing Linux FUSE keep-cache hits at 6.98 microseconds alternating with async kqueue and FSEvents host-edit invalidation delivering fresh bytes in 1.33 milliseconds.</desc>
${defs("seq")}
  <rect width="100%" height="100%" fill="${SKIN.paper}"/>

  <!-- Lifelines (drawn before frames, activations, and arrows) -->
${lifeline(X_HOST, 92, 472)}
${lifeline(X_WATCH, 92, 472)}
${lifeline(X_VFS, 92, 472)}
${lifeline(X_GUEST, 92, 472)}

  <!-- Combined ALT fragment frame -->
  <rect x="88" y="196" width="812" height="260" rx="4" fill="${SKIN.ink02}" stroke="${SKIN.ink22}" stroke-width="1"/>
  <rect x="88" y="196" width="44" height="16" rx="2" fill="${SKIN.paper}" stroke="${SKIN.ink22}" stroke-width="1"/>
  <text x="110" y="207" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.12em">ALT</text>
  <rect x="140" y="198" width="212" height="12" rx="2" fill="${SKIN.paper}"/>
  <text x="146" y="207" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}" letter-spacing="0.04em">[unchanged file — warm keep-cache]</text>

  <!-- ALT region divider -->
  <line x1="96" y1="280" x2="892" y2="280" stroke="${SKIN.ink22}" stroke-width="1" stroke-dasharray="4,3"/>
  <rect x="140" y="286" width="204" height="12" rx="2" fill="${SKIN.paper}"/>
  <text x="146" y="295" fill="${SKIN.muted}" font-size="8" font-family="${SKIN.fontMono}" letter-spacing="0.04em">[else: macOS edit or atomic rename]</text>

  <!-- Activation bars -->
${actBar(X_VFS, 120, 48)}
${actBar(X_GUEST, 116, 56)}
${actBar(X_GUEST, 224, 40)}
${actBar(X_WATCH, 320, 44)}
${actBar(X_VFS, 352, 88)}
${actBar(X_GUEST, 384, 56)}

  <!-- Initial warm open -->
${hArrow("seq", X_GUEST - 4, X_VFS + 4, 128, "FUSE_OPEN", { role: "link" })}
${hArrow("seq", X_VFS + 4, X_GUEST - 4, 160, "KEEP_CACHE", { dashed: true })}

  <!-- ALT Region 1: Local page-cache self-loop (headline path) -->
  <path d="M ${X_GUEST + 4},232 H ${X_GUEST + 40} Q ${X_GUEST + 48},232 ${X_GUEST + 48},240 V 252 Q ${X_GUEST + 48},260 ${X_GUEST + 40},260 H ${X_GUEST + 4}" fill="none" stroke="${SKIN.accent}" stroke-width="1.4" marker-end="url(#seq-arrow-accent)"/>
  <rect x="${X_GUEST - 168}" y="236" width="152" height="14" rx="2" fill="${SKIN.paper}"/>
  <text x="${X_GUEST - 92}" y="246" fill="${SKIN.accent}" font-size="8" font-weight="600" font-family="${SKIN.fontMono}" text-anchor="middle" letter-spacing="0.06em">CACHE HIT · 6.98 US</text>

  <!-- ALT Region 2: Live host-edit invalidation -->
${hArrow("seq", X_HOST + 4, X_WATCH - 4, 328, "ATOMIC RENAME", { role: "muted" })}
${hArrow("seq", X_WATCH + 4, X_VFS - 4, 356, "KQUEUE EVENT", { dashed: true, open: true })}
${hArrow("seq", X_VFS + 4, X_GUEST - 4, 388, "INVAL 1.33MS", { role: "accent", dashed: true, open: true })}
${hArrow("seq", X_GUEST - 4, X_VFS + 4, 416, "REVALIDATE", { role: "link" })}
${hArrow("seq", X_VFS + 4, X_GUEST - 4, 440, "FRESH BYTES", { dashed: true })}

  <!-- Actor headers -->
${actorBox(X_HOST, "HOST", "macOS Editor", "git · IDE · atomic")}
${actorBox(X_WATCH, "WATCH", "kqueue / FSEvents", "0 .fseventsd files")}
${actorBox(X_VFS, "SERVER", "VirtioFs (1Q)", "micropod-vmm", true)}
${actorBox(X_GUEST, "GUEST", "Linux FUSE", "keep-cache · 7.3.5")}

  <!-- Horizontal bottom legend -->
${legendStrip(960, 508, [
  { kind: "accent-line", label: "6.98 us local cache hit" },
  { kind: "link", label: "Sync FUSE RPC" },
  { kind: "dashed", label: "Return / async notify" },
  { kind: "focal", label: "Single-queue FUSE core" },
])}
</svg>`;

// ============================================================================
// 4. ARCHITECTURE: Multi-Tenant Cuttlefish CI & 15-Ecosystem Cache Isolation
// ============================================================================
const archCuttlefishSvg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 960 444" width="960" height="444" role="img" aria-labelledby="arch-cuttlefish-multitenant-title arch-cuttlefish-multitenant-desc">
  <title id="arch-cuttlefish-multitenant-title">Multi-Tenant Cuttlefish CI and 15-Tool Cache Isolation</title>
  <desc id="arch-cuttlefish-multitenant-desc">Architecture showing trusted main branch jobs and untrusted pull request jobs routed through per-family delegated Docker sockets into scoped containers and copy-on-write 15-ecosystem caches with zero cross-job visibility.</desc>
${defs("cf")}
  <rect width="100%" height="100%" fill="${SKIN.paper}"/>

  <!-- Zones -->
${zone(28, 28, 224, 336, "CI RIG JOBS")}
${zone(336, 28, 260, 336, "FAMILY POLICY GATE")}
${zone(680, 28, 252, 336, "SHARED HVF VM (48G)")}

  <!-- Orthogonal connectors (strictly separated channels, fanned ports) -->
${hArrow("cf", 232, 356, 128, "FAMILY A", { role: "accent" })}
${hArrow("cf", 232, 356, 280, "FAMILY B", { role: "link" })}
${hArrow("cf", 576, 700, 128, "SCOPED API", { role: "accent" })}
${hArrow("cf", 576, 700, 280, "OVERLAY COW", { role: "link" })}
${vArrow("cf", 464, 172, 240, "TAG + ACL", { role: "muted" })}
${vArrow("cf", 804, 172, 240, "MOUNT R/W", { dashed: true })}

  <!-- Nodes (6 total) -->
${nodeBox(48, 88, 184, 80, "TRUSTED", "Main Branch CI", "Go · npm · kind · PG")}
${nodeBox(48, 240, 184, 80, "UNTRUSTED", "Fork Pull Request", "No priv · sealed RO")}

${nodeBox(356, 88, 220, 84, "ISOLATION", "Family Socket Proxy", "0/2 neighbour leak", { focal: true })}
${nodeBox(356, 240, 220, 80, "POLICY", "Cache & Image ACL", "Scoped tags · fence")}

${nodeBox(700, 88, 212, 80, "WORKLOAD", "Scoped kind & Pods", "12.7s k3s · 0.83s load")}
${nodeBox(700, 240, 212, 84, "STORAGE", "15-Tool caches.ext4", "0.35s Go · CoW PRs", { focal: true })}

  <!-- Legend -->
${legendStrip(960, 408, [
  { kind: "focal", label: "Isolation & cache core" },
  { kind: "accent-line", label: "Trusted R/W path" },
  { kind: "link", label: "Untrusted CoW PR path" },
  { kind: "dashed", label: "Scoped volume mount" },
])}
</svg>`;

const DIAGRAMS = [
  {
    slug: "arch-hvf-topology",
    eyebrow: "ARCHITECTURE · HOST TO GUEST",
    title: "One Rust HVF VMM across host, Virtio, and Linux 7.3.5",
    subtitle:
      "How Swift CLI/MCP surfaces, APFS/kqueue host watchers, micropod-vmm devices, and Linux guest containerd connect without Docker Desktop or Virtualization.framework indirection.",
    viewBoxW: 960,
    svg: archHvfSvg,
  },
  {
    slug: "layers-isolation-stack",
    eyebrow: "MODELLING · ISOLATION LAYERS",
    title: "Five layers from Apple Silicon EL1 to multi-tenant CI",
    subtitle:
      "Shared container engines, ephemeral HVF sandboxes, and persistent Linux VMs all ride the same Rust VMM and paravirtualised Virtio plane.",
    viewBoxW: 960,
    svg: layersStackSvg,
  },
  {
    slug: "seq-virtiofs-coherence",
    eyebrow: "INNER WORKINGS · CACHE COHERENCE",
    title: "Keeping Virtio-FS warm at 6.98 µs with 1.33 ms edit visibility",
    subtitle:
      "Unchanged files hit Linux page cache locally; host edits stream FUSE invalidation notifications over the single-queue VirtioFs device without writing .fseventsd files.",
    viewBoxW: 960,
    svg: seqVirtiofsSvg,
  },
  {
    slug: "arch-cuttlefish-multitenant",
    eyebrow: "MULTI-TENANT RIG · CACHE & SOCKET ISOLATION",
    title: "Per-family Docker sockets and volatile CoW pull-request caches",
    subtitle:
      "Trusted jobs write directly to the 15-ecosystem caches.ext4 store while fork pull requests read sealed stores through volatile overlayfs views and see 0 of 2 neighbour containers.",
    viewBoxW: 960,
    svg: archCuttlefishSvg,
  },
];

for (const d of DIAGRAMS) {
  writeFileSync(join(OUT_DIR, `${d.slug}.html`), wrapStandaloneHtml(d));
}

// Self-contained JS map for direct inline embedding on landing/index.html & landing/benchmarks/index.html
const mapObj = {};
for (const d of DIAGRAMS) mapObj[d.slug] = d.svg;
const embedJs = `/* Auto-generated by docs/diagrams/build-editorial-diagrams.mjs (diagram-design verified) */
window.MICROPOD_DIAGRAMS = ${JSON.stringify(mapObj)};
`;
writeFileSync(join(OUT_DIR, "editorial-diagrams.js"), embedJs);
console.log("wrote", DIAGRAMS.map((d) => `${d.slug}.html`).join(", "), "+ editorial-diagrams.js");
