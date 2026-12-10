import { mkdirSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const SKILLS_DIR = process.env.SKILLS_DIR || join(homedir(), ".agents/skills");
const k = await import(pathToFileURL(join(SKILLS_DIR, "anatomy/kit/iso-kit.mjs")).href);
const { kitScript } = await import(pathToFileURL(join(SKILLS_DIR, "anatomy/scripts/inline-kit.mjs")).href);

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, "../..");
const OUT_DIR = join(ROOT, "landing/diagrams");
mkdirSync(OUT_DIR, { recursive: true });

const WIDTH = 640;
const HEIGHT = 420;

const PLATE = { x: -136, y: -74, w: 280, d: 148, r: 8 };
const PLATE_H = 12;
const FOOT_H = 5;

const DIE = { x: -120, y: -32, w: 66, d: 64, r: 4 };
const DIE_LOW_H = 10;
const DIE_H = 24;
const PISTON_COORDS = [
  [-102, -14],
  [-72, -14],
  [-102, 14],
  [-72, 14],
];

const MAG = { x: -42, y: -64, w: 46, d: 34, r: 3 };
const MAG_H = 22;
const POST = [-24, -47];
const POST_TOP = 122;
const CLAMP_Z = 100;

const DIAL = [58, 0];
const DIAL_R = 22;
const DIAL_Z = 80;
const DIAL_H = 11;
const DIAL_TOP = DIAL_Z + DIAL_H;
const PER_TURN = 24;

const RAIL_FROM = -26;
const RAIL_TO = 132;
const CARRIAGE = { x: -38, y: -24, w: 76, d: 48, r: 3 };
const CARRIAGE_Z = 3.4;
const CARRIAGE_TOP = 9.0;

const MODES = [
  {
    id: "fsync",
    short: "Fsync MQ=4",
    height: 20,
    readout: "VirtioBlk MQ=4 · 87.9k IOPS (4.09×) · 5,988 MiB/s",
    pistons: [5.0, 5.0, 5.0, 5.0],
    amp: [1.8, 1.8, 1.8, 1.8],
    freq: 5.2,
  },
  {
    id: "tso4",
    short: "eth0 TSO4",
    height: 15.5,
    readout: "eth0 TSO4 · 7,200 MiB/s 1-stream (1.91× · 58.8 Gbps)",
    pistons: [4.6, 4.6, 1.8, 1.8],
    amp: [1.5, 1.5, 0.4, 0.4],
    freq: 4.0,
  },
  {
    id: "boot",
    short: "Cold Boot",
    height: 10.5,
    readout: "hvc0 boot · 98.4 ms unloaded · 236 MMIO exits (154×)",
    pistons: [4.2, 1.6, 1.0, 1.0],
    amp: [1.4, 0.4, 0.2, 0.2],
    freq: 3.1,
  },
  {
    id: "idle",
    short: "Idle WFI",
    height: 5,
    readout: "idle WFI · 27.5/s wakeups · 0.30% CPU · 115.7 MiB",
    pistons: [0.4, 0.4, 0.4, 0.4],
    amp: [0.0, 0.0, 0.0, 0.0],
    freq: 0.5,
  },
];

const BLOCKS = MODES.map((m) => m.height);
const BLOCK_W = 14.5;
const STEP = 17.5;
const FIRST_BLOCK_X = -33.5;
const TIP_R = 2.8;
const CENTRE = FIRST_BLOCK_X + BLOCK_W / 2;
const STOPS = BLOCKS.map((_, index) => DIAL[0] - CENTRE - STEP * index);
const REACH = [STOPS[STOPS.length - 1] - 4, STOPS[0] + 4];

const P = k.fitProjection(
  [
    ...k.boxCorners(PLATE, -PLATE_H - FOOT_H, 0),
    [POST[0], POST[1], POST_TOP + 3],
    [DIAL[0] + DIAL_R + 6, 0, DIAL_TOP + 2],
    [DIE.x, DIE.y, DIE_H + 16],
  ],
  WIDTH,
  HEIGHT,
  { pad: 24, azimuth: 41, elevation: 30 },
);

const at = (point) => k.iso(point, P);
const S = (paths, style) => k.solidSvg(paths, style);
const L = (d, style) => k.lineSvg(d, style);
const D = (points, style) => k.dotsSvg(points, style);
const byDepth = (points) =>
  [...points].sort(
    (a, b) => k.depthOf([a[0], a[1], 0], P) - k.depthOf([b[0], b[1], 0], P),
  );

function plate() {
  const out = [
    `<path class="iso-halo" d="${k.haloOf(PLATE, -PLATE_H - FOOT_H, PLATE_H, P)}"/>`,
  ];
  for (const [x, y] of byDepth(k.corners(PLATE, 22))) {
    out.push(
      S(k.cylinder(x, y, 7.4, -PLATE_H - FOOT_H, 1.8, P, 28), { tone: "lo" }),
    );
    out.push(
      S(k.cylinder(x, y, 5.6, -PLATE_H - FOOT_H + 1.8, FOOT_H - 1.8, P, 28), {
        tone: "mid",
      }),
    );
  }
  out.push(S(k.slabOf(PLATE, -PLATE_H, PLATE_H, P, 8, 1.6), { tone: "mid" }));
  out.push(L(k.planOutline(k.insetPlan(PLATE, 5), 0, P), { tone: "lo" }));

  const screws = k.corners(PLATE, 10);
  out.push(
    L(
      screws.map(([x, y]) => k.ring(x, y, 2.3, 0, P, 16)).join(""),
      { tone: "lo" },
    ),
  );
  out.push(D(screws.map(([x, y]) => at([x, y, 0])), { size: 0.55 }));

  // Front graduated ruler strip
  const strip = { x: -116, y: PLATE.y + PLATE.d - 16, w: 240, d: 7.5, r: 1 };
  out.push(S(k.slabOf(strip, 0, 0.7, P, 3), { tone: "lo", crease: "none" }));
  const ticks = k.topTicks(
    strip.x + 5,
    strip.x + strip.w - 5,
    4,
    5,
    strip.y + 0.8,
    0.7,
    [2.1, 3.8],
    P,
  );
  out.push(L(ticks.minor, { tone: "lo" }), L(ticks.major, { tone: "mid" }));
  out.push(
    D(
      [
        at([strip.x + 2.2, strip.y + 3.7, 0.7]),
        at([strip.x + strip.w - 2.2, strip.y + 3.7, 0.7]),
      ],
      { size: 0.45 },
    ),
  );

  // Back-right unobstructed specification nameplate
  const badge = { x: 82, y: -62, w: 50, d: 18, r: 1.5 };
  out.push(S(k.slabOf(badge, 0, 0.9, P, 3), { tone: "lo", crease: "none" }));
  out.push(
    D(
      k.corners(badge, 2.8).map(([x, y]) => at([x, y, 0.9])),
      { size: 0.4, tone: "mid" },
    ),
  );
  out.push(
    k.faceTextSvg(
      k.topMatrix([badge.x + badge.w / 2, badge.y + 7.2], 0.9, P, "x"),
      "HVF · M5",
      { size: 3.1, tone: "mid", anchor: "middle" },
    ),
  );
  out.push(
    L(
      k.lineOnTop(
        [badge.x + 7, badge.y + 12.6],
        [badge.x + badge.w - 7, badge.y + 12.6],
        0.9,
        P,
      ),
      { tone: "faint", free: true },
    ),
  );

  return out.join("");
}

function siliconDieAndPistons() {
  const out = [];
  // Stepped heatsink plinth
  out.push(
    S(k.slabOf(DIE, 0, DIE_LOW_H, P, 6, 0.8), {
      tone: "mid",
      inner: L(k.sideSeam(DIE, 5, P, 6), { tone: "faint" }),
    }),
  );
  const dieUpper = k.insetPlan(DIE, 2);
  out.push(
    S(k.slabOf(dieUpper, DIE_LOW_H, DIE_H - DIE_LOW_H, P, 5, 0.7), {
      tone: "mid",
      inner: L(k.sideSeam(dieUpper, DIE_LOW_H + 7, P, 5), { tone: "faint" }),
    }),
  );
  out.push(
    L(k.planOutline(k.insetPlan(dieUpper, 3.2), DIE_H, P, 4), {
      tone: "faint",
    }),
  );
  // Corner socket bolts on die deck
  const bolts = k.corners(dieUpper, 5.2);
  out.push(D(bolts.map(([x, y]) => at([x, y, DIE_H])), { size: 0.45 }));

  // Deck-level signal bus wire from die front-right terminal along visible deck into rail end-stop
  out.push(
    S(
      k.cylinder(DIE.x + DIE.w, 22, 2.6, 0, 5.5, P, 18),
      { tone: "mid" },
    ),
  );
  out.push(
    k.wireSvg(
      [DIE.x + DIE.w, 22, 5.5],
      [RAIL_FROM - 3, 22, 8.2],
      {
        via: [
          [DIE.x + DIE.w + 9, 22, 1.0],
          [RAIL_FROM - 9, 22, 1.0],
        ],
        tone: "mid",
        ends: "both",
        size: 1.1,
      },
      P,
    ),
  );

  // Sort the 4 vCPU / virtqueue piston assemblies back-to-front
  const indexed = PISTON_COORDS.map(([x, y], i) => ({ x, y, i })).sort(
    (a, b) => k.depthOf([a.x, a.y, DIE_H], P) - k.depthOf([b.x, b.y, DIE_H], P),
  );

  for (const { x, y, i } of indexed) {
    // Fixed machined guide bushing
    out.push(S(k.cylinder(x, y, 7.2, DIE_H, 4.8, P, 24, 0.4), { tone: "mid" }));
    out.push(L(k.ring(x, y, 5.0, DIE_H + 4.8, P, 20), { tone: "lo" }));
    // Moving piston rod (deeply seated so it never leaves bore at max stroke) + stepped cap
    const pBody = [
      S(k.cylinder(x, y, 3.6, DIE_H + 2.2, 13.8, P, 20), {
        tone: "hi",
        crease: "none",
      }),
      S(k.cylinder(x, y, 5.8, DIE_H + 16.0, 3.4, P, 24, 0.4), {
        tone: "hi",
        lit: i === 0,
      }),
      D([at([x, y, DIE_H + 19.4])], { size: 0.45, tone: "hi" }),
    ].join("");
    out.push(
      `<g data-part="piston-${i}" transform="${k.translateAlong(P, [0, 0, MODES[2].pistons[i]])}">${pBody}</g>`,
    );
  }

  return out.join("");
}

function rails() {
  const out = [];
  // Left end-stop block (painted before rails)
  out.push(
    S(
      k.slabOf({ x: RAIL_FROM - 6, y: -25, w: 6, d: 50, r: 1.2 }, 0, 8.2, P, 3, 0.5),
      { tone: "mid" },
    ),
  );
  out.push(
    D(
      [at([RAIL_FROM - 3, -19, 8.2]), at([RAIL_FROM - 3, 19, 8.2])],
      { size: 0.45 },
    ),
  );
  // Twin steel guide rails
  for (const y of [-21, 16]) {
    out.push(
      S(
        k.slabOf({ x: RAIL_FROM, y, w: RAIL_TO - RAIL_FROM, d: 5, r: 1 }, 0, 3.4, P, 3, 0.4),
        { tone: "mid" },
      ),
    );
    out.push(
      D(
        [RAIL_FROM + 8, (RAIL_FROM + RAIL_TO) / 2, RAIL_TO - 8].map((x) =>
          at([x, y + 2.5, 3.4]),
        ),
        { size: 0.4 },
      ),
    );
  }
  // Centre detent strip on plate deck between rails
  out.push(
    D(
      [18, 42, 66, 90].map((x) => at([x, 0, 0])),
      { size: 0.55, tone: "lo" },
    ),
  );
  // Right end-stop block
  out.push(
    S(
      k.slabOf({ x: RAIL_TO, y: -25, w: 6, d: 50, r: 1.2 }, 0, 8.2, P, 3, 0.5),
      { tone: "mid" },
    ),
  );
  out.push(
    D(
      [at([RAIL_TO + 3, -19, 8.2]), at([RAIL_TO + 3, 19, 8.2])],
      { size: 0.45 },
    ),
  );
  return out.join("");
}

function fixture() {
  const out = [];
  // Two-tier magnetic stand base
  out.push(
    S(k.slabOf(MAG, 0, 10, P, 5, 0.7), {
      tone: "mid",
      inner: L(k.sideSeam(MAG, 5, P, 5), { tone: "faint" }),
    }),
  );
  out.push(
    S(k.slabOf(k.insetPlan(MAG, 0.8), 10, MAG_H - 10, P, 5, 0.7), {
      tone: "mid",
    }),
  );
  out.push(L(k.planOutline(k.insetPlan(MAG, 3), MAG_H, P, 4), { tone: "faint" }));
  out.push(
    D(
      [
        at([MAG.x + 5, MAG.y + 5, MAG_H]),
        at([MAG.x + 5, MAG.y + MAG.d - 5, MAG_H]),
        at([MAG.x + MAG.w - 5, MAG.y + 5, MAG_H]),
      ],
      { size: 0.45 },
    ),
  );

  // Knurled magnetic lock dial
  const knob = [MAG.x + 33, MAG.y + 20];
  out.push(S(k.cylinder(knob[0], knob[1], 5.6, MAG_H, 4, P, 28), { tone: "mid" }));
  out.push(L(k.knurl(knob[0], knob[1], 5.6, MAG_H, MAG_H + 4, 30, P), { tone: "lo" }));
  out.push(
    L(k.lineOnTop([knob[0], knob[1]], [knob[0] + 5.6, knob[1]], MAG_H + 4, P), {
      tone: "hi",
    }),
  );
  out.push(D([at([knob[0], knob[1], MAG_H + 4])], { size: 0.5, tone: "hi" }));

  // Vertical stand pillar, clamp, thumbscrew, and cantilever arm
  out.push(S(k.cylinder(POST[0], POST[1], 5.2, MAG_H, 4, P, 28), { tone: "mid" }));
  out.push(
    S(k.cylinder(POST[0], POST[1], 3.3, MAG_H + 4, CLAMP_Z - 4 - MAG_H - 4, P, 28), {
      tone: "mid",
      crease: "none",
    }),
  );
  out.push(
    L([56, 76].map((z) => k.sideArc(POST[0], POST[1], 3.3, z, P, 16)).join(""), {
      tone: "faint",
    }),
  );

  const clamp = { x: POST[0] - 7, y: POST[1] - 7, w: 14, d: 14, r: 2.4 };
  out.push(S(k.slabOf(clamp, CLAMP_Z - 4, 12, P, 4, 0.6), { tone: "mid" }));
  out.push(
    S(k.cylinder(POST[0], POST[1], 3.3, CLAMP_Z + 8, POST_TOP - CLAMP_Z - 8, P, 28), {
      tone: "mid",
      crease: "none",
    }),
  );
  out.push(S(k.cylinder(POST[0], POST[1], 4.0, POST_TOP, 2.2, P, 28), { tone: "mid" }));

  // Cantilever arm from pillar clamp straight across to dial gauge lug
  // Two orthogonal arms: along +y from POST[1] (-47) to 0, then along +x to DIAL[0] - DIAL_R
  const armY = { x: POST[0] - 3, y: clamp.y + clamp.d - 1, w: 6, d: 47 - 7 + 4, r: 1.6 };
  out.push(S(k.slabOf(armY, CLAMP_Z, 4.2, P, 3, 0.4), { tone: "mid" }));
  const elbow = { x: POST[0] - 5, y: -5, w: 10, d: 10, r: 2 };
  out.push(S(k.slabOf(elbow, CLAMP_Z - 1, 6.2, P, 3, 0.5), { tone: "mid" }));
  out.push(D([at([POST[0], 0, CLAMP_Z + 5.2])], { size: 0.5 }));
  const armX = {
    x: POST[0] + 4,
    y: -3,
    w: DIAL[0] - DIAL_R - (POST[0] + 4) + 2,
    d: 6,
    r: 1.8,
  };
  out.push(S(k.slabOf(armX, CLAMP_Z, 4.2, P, 4, 0.4), { tone: "mid" }));
  out.push(
    D(
      [at([armX.x + 5, 0, CLAMP_Z + 4.2]), at([armX.x + armX.w - 6, 0, CLAMP_Z + 4.2])],
      { size: 0.45 },
    ),
  );

  // Locking thumbscrew on pillar clamp
  const thumb = [clamp.x - 3, clamp.y + 7];
  out.push(
    S(
      k.slabOf({ x: clamp.x - 3, y: thumb[1] - 1.4, w: 3.4, d: 2.8, r: 0.8 }, CLAMP_Z + 1, 4, P, 2),
      { tone: "mid", crease: "none" },
    ),
  );
  out.push(S(k.cylinder(thumb[0] - 1.4, thumb[1], 2.7, CLAMP_Z, 6, P, 20), { tone: "mid" }));
  out.push(L(k.knurl(thumb[0] - 1.4, thumb[1], 2.7, CLAMP_Z, CLAMP_Z + 6, 18, P), { tone: "lo" }));
  return out.join("");
}

function carriage() {
  const out = [
    `<path class="iso-halo" d="${k.haloOf(k.insetPlan(CARRIAGE, 3), CARRIAGE_Z, 0.1, P)}" style="filter:blur(4px)"/>`,
  ];
  out.push(
    S(k.slabOf(CARRIAGE, CARRIAGE_Z, CARRIAGE_TOP - CARRIAGE_Z, P, 5, 0.6), {
      tone: "mid",
    }),
  );
  out.push(
    D(
      [-30, -10, 10, 30].map((x) =>
        at([x, CARRIAGE.y + CARRIAGE.d - 2.6, CARRIAGE_TOP]),
      ),
      { size: 0.4, tone: "lo" },
    ),
  );
  out.push(
    L(
      k.lineOnTop([CARRIAGE.x, -16], [CARRIAGE.x + CARRIAGE.w, -16], CARRIAGE_TOP, P),
      { tone: "faint" },
    ),
  );
  out.push(
    L(
      k.lineOnTop([CARRIAGE.x, 16], [CARRIAGE.x + CARRIAGE.w, 16], CARRIAGE_TOP, P),
      { tone: "faint" },
    ),
  );

  // 4 stepped workload profile gauge blocks (Idle, Boot, Fsync, TSO4)
  BLOCKS.forEach((height, index) => {
    const plan = {
      x: FIRST_BLOCK_X + STEP * index,
      y: -12,
      w: BLOCK_W,
      d: 24,
      r: 1.2,
    };
    out.push(
      S(k.slabOf(plan, CARRIAGE_TOP, height, P, 3, 0.5), {
        tone: "hi",
        crease: "lo",
      }),
    );
    out.push(
      L(k.planOutline(k.insetPlan(plan, 2.2), CARRIAGE_TOP + height, P, 3), {
        tone: "faint",
      }),
    );
    out.push(
      D(
        [at([plan.x + plan.w / 2, 0, CARRIAGE_TOP + height])],
        { size: 0.45, tone: index === 0 ? "hi" : "mid" },
      ),
    );
  });

  // Front knurled carriage handle
  const handle = [CARRIAGE.x + CARRIAGE.w - 10, CARRIAGE.y + CARRIAGE.d + 3.2];
  out.push(
    S(
      k.slabOf({ x: handle[0] - 2, y: CARRIAGE.y + CARRIAGE.d - 1, w: 4, d: 4.2, r: 1 }, CARRIAGE_Z + 1, 3, P, 2),
      { tone: "mid", crease: "none" },
    ),
  );
  out.push(S(k.cylinder(handle[0], handle[1] + 1, 3.1, CARRIAGE_Z, 5.2, P, 20), { tone: "mid" }));
  out.push(L(k.knurl(handle[0], handle[1] + 1, 3.1, CARRIAGE_Z, CARRIAGE_Z + 5.2, 18, P), { tone: "lo" }));
  return out.join("");
}

function plunger() {
  const out = [];
  out.push(S(k.cylinder(DIAL[0], DIAL[1], TIP_R, 0, 2.5, P, 20), { tone: "hi", lit: true }));
  out.push(S(k.cylinder(DIAL[0], DIAL[1], 1.5, 2.5, 50, P, 16), { tone: "hi", crease: "none", lit: true }));
  return out.join("");
}

function dial() {
  const out = [];
  const [x, y] = DIAL;
  // Stem barrel guide
  out.push(S(k.cylinder(x, y, 3.1, 52, DIAL_Z - 52, P, 20), { tone: "mid" }));
  out.push(L(k.sideArc(x, y, 3.1, 60, P, 12), { tone: "lo" }));
  // Mounting lug meeting cantilever arm
  out.push(
    S(
      k.slabOf({ x: x - DIAL_R - 6, y: -4.2, w: 8.5, d: 8.4, r: 1.5 }, DIAL_Z + 2, CLAMP_Z - DIAL_Z - 2, P, 3, 0.4),
      { tone: "mid" },
    ),
  );
  // Main dial gauge body + knurled bezel
  out.push(S(k.cylinder(x, y, DIAL_R, DIAL_Z, DIAL_H, P, 64, 0.9), { tone: "hi", crease: "lo" }));
  out.push(L(k.knurl(x, y, DIAL_R, DIAL_TOP - 3.6, DIAL_TOP, 88, P, 0.3), { tone: "lo" }));
  out.push(L(k.sideArc(x, y, DIAL_R, DIAL_TOP - 3.6, P, 42), { tone: "faint" }));
  out.push(L(k.ring(x, y, DIAL_R - 2.4, DIAL_TOP, P, 64), { tone: "lo" }));

  // 50 precision radial dial ticks
  const ticks = k.radialTicks(x, y, DIAL_R - 3.2, 50, 5, DIAL_TOP, [1.4, 3.1], P);
  out.push(L(ticks.minor, { tone: "lo" }), L(ticks.major, { tone: "mid" }));

  // Side calibration crown
  out.push(S(k.slabOf({ x: x + DIAL_R - 1, y: -2.4, w: 5.2, d: 4.8, r: 1.2 }, DIAL_Z + 2.2, 5.2, P, 3), { tone: "mid" }));
  out.push(S(k.slabOf({ x: x + DIAL_R + 3.8, y: -3.2, w: 2.8, d: 6.4, r: 1.2 }, DIAL_Z + 1.4, 6.8, P, 3), { tone: "mid" }));

  // Center jewel cap & face scale text
  out.push(L(k.ring(x, y, 1.8, DIAL_TOP, P, 16), { tone: "mid" }));
  out.push(
    k.faceTextSvg(k.topMatrix([x, y + 9.5], DIAL_TOP, P, "x"), "HVF", {
      size: 2.6,
      tone: "lo",
      anchor: "middle",
    }),
  );
  return out.join("");
}

const needleAt = (turn) => {
  const angle = turn * Math.PI * 2;
  const [x, y] = DIAL;
  return k.lineOnTop(
    [x - Math.sin(angle) * 3.6, y + Math.cos(angle) * 3.6],
    [x + Math.sin(angle) * (DIAL_R - 4.2), y - Math.cos(angle) * (DIAL_R - 4.2)],
    DIAL_TOP + 0.2,
    P,
  );
};

const startIdx = 2; // Cold Boot (98.4 ms)
const startX = STOPS[startIdx];

const svg = k.figureSvg({
  width: WIDTH,
  height: HEIGHT,
  label:
    "Isometric HVF VMM test bench: an Apple Silicon four-piston manifold block feeds a dual-rail descriptor carriage carrying four measured Micropod workload blocks (Idle WFI, Cold Boot hvc0, Fsync Storm MQ=4, and eth0 TSO4). Moving the carriage raises the spring-loaded dial gauge plunger and sweeps the needle while the vCPU pistons match each workload's real activity.",
  body: [
    plate(),
    fixture(),
    siliconDieAndPistons(),
    rails(),
    `<g data-part="carriage" transform="${k.translateAlong(P, [startX, 0, 0])}">${carriage()}</g>`,
    `<g data-part="plunger" transform="${k.translateAlong(P, [0, 0, CARRIAGE_TOP + BLOCKS[startIdx]])}">${plunger()}</g>`,
    dial(),
    `<path data-part="needle" class="iso-line" data-tone="lit" data-free="start" d="${needleAt(BLOCKS[startIdx] / PER_TURN)}" style="stroke-width:1.2"/>`,
  ],
});

const liveBody = `
const P = ${JSON.stringify(P)};
const MODES = ${JSON.stringify(MODES)};
const BLOCKS = ${JSON.stringify(BLOCKS)};
const DIAL = ${JSON.stringify(DIAL)};
const DIAL_R = ${DIAL_R}, DIAL_TOP = ${DIAL_TOP}, PER_TURN = ${PER_TURN}, STEP = ${STEP}, BLOCK_W = ${BLOCK_W}, FIRST_BLOCK_X = ${FIRST_BLOCK_X}, TIP_R = ${TIP_R}, BASE = ${CARRIAGE_TOP};
const REACH = ${JSON.stringify(REACH)};
const stops = ${JSON.stringify(STOPS)};

function mountVmmRig(root) {
  const stage = root.querySelector(".iso-stage");
  const svg = stage.querySelector("svg");
  const carriage = svg.querySelector('[data-part="carriage"]');
  const plunger = svg.querySelector('[data-part="plunger"]');
  const needle = svg.querySelector('[data-part="needle"]');
  const pistons = [0, 1, 2, 3].map((i) => svg.querySelector('[data-part="piston-' + i + '"]'));
  const readout = root.querySelector("[data-readout]");
  const modeBtns = Array.from(root.querySelectorAll("[data-rig-mode]"));
  const pauseBtn = root.querySelector("[data-rig-pause]");
  const still = matchMedia("(prefers-reduced-motion: reduce)");
  let paused = false;
  const clamp = (value, low, high) => Math.min(high, Math.max(low, value));

  const heightUnder = (cx) => {
    let top = BASE;
    BLOCKS.forEach((height, index) => {
      const from = cx + FIRST_BLOCK_X + STEP * index;
      const to = from + BLOCK_W;
      if (to > DIAL[0] - TIP_R && from < DIAL[0] + TIP_R) top = Math.max(top, BASE + height);
    });
    return top;
  };

  const modeUnder = (cx) => {
    let best = 0;
    let dist = Infinity;
    stops.forEach((s, i) => {
      const d = Math.abs(cx - s);
      if (d < dist) { dist = d; best = i; }
    });
    return best;
  };

  const needleAt = ${needleAt.toString().replace("k.lineOnTop", "lineOnTop")};

  let x = ${startX}, target = x, tip = { at: BASE + BLOCKS[${startIdx}], rate: 0 };
  let pPos = MODES[${startIdx}].pistons.slice();
  let frame = 0, last = 0, clock = ${startIdx} * 2.8, phase = 0, touring = !still.matches, visible = false, idleTimer = 0;
  let lastMode = ${startIdx};

  const tourAt = (t) => stops[Math.floor(t / 2.8) % stops.length];

  function syncButtons(idx) {
    if (idx === lastMode && modeBtns.length) return;
    lastMode = idx;
    modeBtns.forEach((btn, i) => {
      const active = i === idx;
      btn.setAttribute("aria-pressed", active ? "true" : "false");
      btn.classList.toggle("rig-pill--active", active);
    });
  }

  function draw() {
    carriage.setAttribute("transform", translateAlong(P, [x, 0, 0]));
    plunger.setAttribute("transform", translateAlong(P, [0, 0, tip.at]));
    needle.setAttribute("d", needleAt((tip.at - BASE) / PER_TURN));
    for (let i = 0; i < 4; i++) {
      if (pistons[i]) pistons[i].setAttribute("transform", translateAlong(P, [0, 0, pPos[i]]));
    }
    const idx = modeUnder(x);
    syncButtons(idx);
    const m = MODES[idx];
    if (readout && readout.textContent !== m.readout) readout.textContent = m.readout;
    stage.setAttribute("aria-valuenow", String(idx));
    stage.setAttribute("aria-valuetext", m.readout);
  }

  function tick(now) {
    const dt = last ? Math.min((now - last) / 1000, 1 / 30) : 1 / 60;
    last = now;
    const calm = still.matches || paused;
    if (touring && !paused) { clock += dt; target = tourAt(clock); }
    x = calm ? target : x + (target - x) * (1 - Math.exp(-dt / 0.24));
    if (Math.abs(target - x) < 0.01) x = target;

    const want = heightUnder(x);
    const stiff = 420, drag = calm ? 2 * Math.sqrt(420) : 26;
    for (let i = 0; i < 4; i++) {
      tip.rate += ((want - tip.at) * stiff - tip.rate * drag) * dt / 4;
      tip.at += tip.rate * dt / 4;
    }
    if (Math.abs(want - tip.at) < 0.005 && Math.abs(tip.rate) < 0.005) { tip.at = want; tip.rate = 0; }

    const idx = modeUnder(x);
    const m = MODES[idx];
    phase += dt * m.freq;
    let pMoving = false;
    for (let i = 0; i < 4; i++) {
      const osc = calm ? 0 : Math.sin(phase + i * 1.35) * m.amp[i];
      const goal = m.pistons[i] + osc;
      const next = calm ? m.pistons[i] : pPos[i] + (goal - pPos[i]) * (1 - Math.exp(-dt / 0.14));
      if (Math.abs(next - pPos[i]) > 0.004 || (!calm && m.amp[i] > 0)) pMoving = true;
      pPos[i] = next;
    }

    draw();
    const settled = !touring && !pMoving && x === target && tip.rate === 0 && tip.at === want;
    frame = visible && !settled ? requestAnimationFrame(tick) : 0;
  }

  const run = () => { if (!frame && visible) { last = 0; frame = requestAnimationFrame(tick); } };
  const steer = (next, pauseMs = 5500) => {
    touring = false;
    target = clamp(next, REACH[0], REACH[1]);
    clearTimeout(idleTimer);
    idleTimer = setTimeout(() => { if (!paused) { touring = !still.matches; clock = modeUnder(target) * 2.8; run(); } }, pauseMs);
    run();
  };

  if (pauseBtn) {
    pauseBtn.addEventListener("click", () => {
      paused = !paused;
      touring = !paused && !still.matches;
      pauseBtn.setAttribute("aria-pressed", paused ? "true" : "false");
      pauseBtn.textContent = paused ? "Resume" : "Pause";
      if (paused) {
        clearTimeout(idleTimer);
        draw();
      } else {
        clock = modeUnder(target) * 2.8;
        run();
      }
    });
  }

  new IntersectionObserver((entries) => {
    visible = entries[entries.length - 1].isIntersecting;
    if (visible) run();
  }, { rootMargin: "120px 0px" }).observe(stage);

  stage.addEventListener("pointermove", (event) => {
    const box = svg.getBoundingClientRect();
    const share = clamp(((event.clientX - box.left) / box.width - 0.22) / 0.56, 0, 1);
    steer(REACH[0] + share * (REACH[1] - REACH[0]));
  });
  stage.addEventListener("pointerleave", () => steer(stops[modeUnder(target)], 3200));
  stage.addEventListener("keydown", (event) => {
    const here = modeUnder(target);
    let to = null;
    if (event.key === "ArrowRight" || event.key === "ArrowUp") to = Math.min(stops.length - 1, here + 1);
    if (event.key === "ArrowLeft" || event.key === "ArrowDown") to = Math.max(0, here - 1);
    if (event.key === "Home") to = 0;
    if (event.key === "End") to = stops.length - 1;
    if (to === null) return;
    event.preventDefault();
    steer(stops[to], 8000);
  });

  modeBtns.forEach((btn, i) => {
    btn.addEventListener("click", () => steer(stops[i], 9000));
  });

  draw();
}
`;

const plateMarkup = k.plateHtml({
  fig: "Fig 1",
  title: "HVF VMM Governor Rig",
  hint: "Hover bench or select workload",
  readout: MODES[startIdx].readout,
  keys: [
    { mark: "lit", label: "Active gauge plunger, dial needle & lead vCPU lane" },
    { mark: "raised", label: "Four measured workload blocks: Idle, Boot, Fsync, TSO4" },
  ],
  caption:
    "Four ARM64 vCPU pistons drive a descriptor carriage across twin rails. Sweeping across stops shows Micropod's measured Gamma telemetry: 27.5/s idle wakeups, 98.4 ms hvc0 cold boot (236 exits), 87.9k IOPS 4-queue VirtioBlk, and 7.2 GiB/s TSO4 eth0.",
  body: `<div class="iso-stage" tabindex="0" role="slider" aria-label="HVF VMM test bench: select workload profile with pointer or arrow keys" aria-valuemin="0" aria-valuemax="3" aria-valuenow="${startIdx}">${svg}</div>`,
});

// 1. Standalone dark + light HTML pages (for Anatomy lines.mjs & capture.mjs verification)
const standaloneScript = `${kitScript()}\n${liveBody}\nmountVmmRig(document);\n`;
writeFileSync(
  join(OUT_DIR, "anatomy-vmm-rig.html"),
  k.pageHtml({
    title: "Micropod HVF VMM Governor Rig",
    theme: "dark",
    body: plateMarkup,
    script: standaloneScript,
  }),
);
writeFileSync(
  join(OUT_DIR, "anatomy-vmm-rig-light.html"),
  k.pageHtml({
    title: "Micropod HVF VMM Governor Rig (Light)",
    theme: "light",
    body: plateMarkup,
    script: standaloneScript,
  }),
);

// 2. Self-contained embed module for landing/index.html (zero external skill deps!)
const embedJs = `/* Auto-generated by docs/diagrams/build-anatomy-vmm-rig.mjs (Anatomy kit) */
(function () {
  var RIG_ISO_CSS = ${JSON.stringify(k.ISO_CSS)};
  var SVG_MARKUP = ${JSON.stringify(svg)};
  ${kitScript()}
  ${liveBody}

  window.mountMicropodVmmRig = function (container) {
    if (!container) return;
    if (!document.getElementById("micropod-iso-css")) {
      var st = document.createElement("style");
      st.id = "micropod-iso-css";
      st.textContent = RIG_ISO_CSS;
      document.head.appendChild(st);
    }
    var stageHost = container.querySelector("[data-iso-svg-host]");
    if (stageHost) stageHost.innerHTML = SVG_MARKUP;
    mountVmmRig(container);
  };
})();
`;
writeFileSync(join(OUT_DIR, "anatomy-vmm-rig-embed.js"), embedJs);
console.log("wrote anatomy-vmm-rig.html, anatomy-vmm-rig-light.html, anatomy-vmm-rig-embed.js");
