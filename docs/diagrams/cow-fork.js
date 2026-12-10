/**
 * CoW Fork: a heavy base snapshot platen holding seven copy-on-write worker
 * slabs above it. At rest the slabs step upward in a quiet architectural fan
 * with the base platen marked bright. Hovering any slab pulls it sideways and
 * lifts it clear while its neighbours part away, staggered outwards by distance
 * on the 700ms lift curve. Each slab carries its worker index as three recessed
 * dots on its corner; the slider sets the stagger in ms.
 */
const {
  Cam, clamp, facing, fit, flatDot, mk, place, pointer, prism, proj, put,
  reflect, register, rings, seg, solid, tdone, tset, tval, tween, disposer,
} = HL;

const N = 8; // 0 = shared base snapshot platen, 1..7 = APFS CoW worker forks
const W = 112, D = 78, R = 10, BEVEL = 1.6;
const BASE_H = 11, SLAB_H = 4.6, GAP = 10.5;
const REST_SHIFT = 1.8;
const PULL_X = 24, PULL_Y = 14, PART_Z = 9, LIFT_Z = 7;

const READOUTS = [
  "base · 258.9m",
  "fork 01 · 10.7ms",
  "fork 02 · 10.7ms",
  "fork 03 · 10.9ms",
  "fork 04 · 11.1ms",
  "fork 05 · 11.2ms",
  "fork 06 · 7m ram",
  "fork 07 · 7m ram",
];

function restZ(i) {
  return i === 0 ? 0 : BASE_H + 5 + (i - 1) * GAP;
}

function mount({ stage, svg, read }, value) {
  const bag = disposer();
  let stag = value;

  // Fit the 2:1 camera to the extreme pulled + lifted pose so nothing clips at intensity 1.
  const topZ = restZ(N - 1) + SLAB_H + PART_Z + LIFT_Z + 4;
  const C = Cam(45, 0.5, 1.48);
  fit(
    C,
    [
      [-8, -8, -14],
      [W + PULL_X + N * REST_SHIFT, D + PULL_Y, 0],
      [W + PULL_X + N * REST_SHIFT, -6, topZ],
      [-6, D + PULL_Y, topZ],
    ],
    200,
    166,
  );
  const P = proj(C);
  const front = facing(C);

  const g = mk("g", {}, svg);
  const [baseRing, baseInner] = rings(0, 0, W, D, R, BEVEL);
  reflect(svg, g, P, front, baseRing, 0, 14);

  // Subtle vertical alignment guides painted behind the slabs (rule 06: guides behind plates)
  const guideG = mk("g", {}, g);
  const gTop = restZ(N - 1) + SLAB_H;
  for (const [gx, gy] of [[10, 10], [W - 10, 10], [10, D - 10]]) {
    mk("path", { d: seg(P(gx, gy, BASE_H), P(gx, gy, gTop)), class: "nf dash" }, guideG);
  }

  // Build 8 slabs bottom-to-top (ascending z -> honest painter's order)
  const slabs = [];
  for (let i = 0; i < N; i++) {
    const h = i === 0 ? BASE_H : SLAB_H;
    const pad = i === 0 ? 0 : 4;
    const [ring, inner] = rings(pad, pad, W - pad, D - pad, i === 0 ? R : R - 2, BEVEL);
    const s = solid(g);
    // Corner index dots on top face (3-bit binary code for worker slabs, 3 lit dots on base)
    const dots = [];
    for (let k = 0; k < 3; k++) {
      const bit = i === 0 ? true : Boolean((i >> k) & 1);
      dots.push({ el: flatDot(s.g, C, 2.0, bit ? "dot m" : "dot off"), bit });
    }
    const rx0 = i * REST_SHIFT;
    const rz0 = restZ(i);
    slabs.push({
      i, h, pad, ring, inner, s, dots,
      tx: tween(rx0),
      ty: tween(0),
      tz: tween(rz0),
      lastKey: "",
    });
  }

  // Static hit geometry along resting slab centres (rule 01: hit areas never move)
  const restPts = slabs.map((sl) => P(W / 2 + sl.i * REST_SHIFT, D / 2, restZ(sl.i) + sl.h / 2));
  const halfX = 96;

  function hit([sx, sy]) {
    if (Math.abs(sx - 200) > halfX) return -1;
    let best = -1;
    let bestDist = 20;
    for (let i = 0; i < N; i++) {
      const dy = Math.abs(sy - restPts[i][1]);
      if (dy < bestDist) {
        bestDist = dy;
        best = i;
      }
    }
    return best;
  }

  function drawSlab(sl, dx, dy, z) {
    const key = `${dx.toFixed(2)},${dy.toFixed(2)},${z.toFixed(2)}`;
    if (key === sl.lastKey) return;
    sl.lastKey = key;
    const shifted = sl.ring.map((q) => ({ u: q.u + dx, v: q.v + dy, nu: q.nu, nv: q.nv }));
    const shiftedIn = sl.inner.map((q) => ({ u: q.u + dx, v: q.v + dy, nu: q.nu, nv: q.nv }));
    put(sl.s, prism(P, front, shifted, shiftedIn, z, z + sl.h));
    const dotY = D - sl.pad - 10 + dy;
    sl.dots.forEach((d, k) => {
      place(d.el, P(W - sl.pad - 12 - k * 9 + dx, dotY, z + sl.h));
    });
  }

  // Initial rest draw + bright accent on shared base snapshot platen (rule 04 & 05)
  slabs.forEach((sl) => {
    drawSlab(sl, sl.i * REST_SHIFT, 0, restZ(sl.i));
    sl.s.sil.classList.toggle("hi", sl.i === 0);
  });
  read.textContent = "rest";

  const loop = register(stage, (_dt, now) => {
    let moving = false;
    for (const sl of slabs) {
      drawSlab(sl, tval(sl.tx, now), tval(sl.ty, now), tval(sl.tz, now));
      if (!tdone(sl.tx, now) || !tdone(sl.ty, now) || !tdone(sl.tz, now)) moving = true;
    }
    return moving;
  });
  bag.add(loop.unregister);

  let act = -1;
  function setActive(a) {
    if (a === act) return;
    const now = performance.now();
    const from = a >= 0 ? a : act;
    act = a;
    for (const sl of slabs) {
      const i = sl.i;
      const delay = Math.abs(i - from) * stag;
      const baseX = i * REST_SHIFT;
      const baseZ = restZ(i);
      let gx = baseX, gy = 0, gz = baseZ;
      if (a >= 0) {
        if (i === a) {
          gx = baseX + PULL_X;
          gy = PULL_Y;
          gz = baseZ + (i === 0 ? 0 : LIFT_Z);
        } else if (i > a) {
          gz = baseZ + PART_Z;
        }
      }
      tset(sl.tx, gx, now, delay);
      tset(sl.ty, gy, now, delay);
      tset(sl.tz, gz, now, delay);
      const bright = a < 0 ? i === 0 : i === a;
      sl.s.sil.classList.toggle("hi", bright);
      sl.dots.forEach((d) => {
        if (d.bit) d.el.setAttribute("class", bright ? "dot" : "dot m");
      });
    }
    read.textContent = a < 0 ? "rest" : READOUTS[a];
    loop.wake();
  }

  bag.add(pointer(stage, { move: (p) => setActive(hit(p)), leave: () => setActive(-1) }));
  bag.add(() => svg.replaceChildren());

  return {
    set: (v) => { stag = v; },
    destroy: bag.dispose,
  };
}

hairline({
  name: "cow-fork",
  means: "Seven copy-on-write VM worker slabs over one shared base snapshot platen; hover parts the stack by distance.",
  rules: [1, 2, 3, 4, 5, 6, 8, 9, 10],
  range: [0, 40, 90],
  tour: [[200, 212], [200, 152], [200, 96], null],
  mount,
});
