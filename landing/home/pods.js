/* Micropod's pods, drawn live. Every pod is the logo in three dimensions: a pointed body, three bars and a chevron that light as it boots.
   field(): the wall of pods behind the opening. yard(): pods leaving down lit lanes, behind the footer.
   Plain WebGL with instancing, no library. Runs only while on screen; holds still for reduced motion.
   Where WebGL is missing, fails or is taken away, flat() draws the same pods on an ordinary canvas, so the page still moves. */
const HALF = 32, UNIT = 1 / 44;                       // the logo is drawn on a 96 by 64 grid
const LIGHT = `
float sat(float x){return clamp(x,0.,1.);}
float h1(float n){return fract(sin(n*127.1)*43758.5453);}
float h2(vec2 p){return fract(sin(dot(p,vec2(12.9898,78.233)))*43758.5453);}
// a dark studio: one long softbox overhead, one low strip behind, a faint floor bounce
vec3 studio(vec3 r,float rough){float s=.05+rough*.55;
 float top=smoothstep(.62-s,.62+s,r.y)*smoothstep(.75+s,.2-s,abs(r.x+.12));
 float back=smoothstep(.22+s,.0,abs(r.y-.26))*smoothstep(-.05,-.8,r.z);
 float side=smoothstep(.12+s,.0,abs(r.x+.86))*smoothstep(-.2,.6,r.y);
 return vec3(.94,.97,1.)*(top*.95+back*1.15+side*.7)+vec3(.018,.02,.024);}`;
const VS = `attribute vec3 p;attribute vec3 n;attribute vec4 a;attribute vec4 b;
uniform mat4 VP;uniform float T,YARD,FLIP,LEN;uniform vec3 M;uniform vec4 W0,W1,W2;uniform vec3 HERO;
varying vec3 vn,vw;varying vec2 vm;varying float vl,vk,vs;varying float vtop;
float wave(vec4 w,vec2 q,out float lit){float d=length(q-w.xy),t=w.z,r=t*9.;float ring=exp(-pow((d-r)*.62,2.))*exp(-t*.55);lit=step(d,r)*smoothstep(7.5,5.,t-d/9.)*w.w;return ring*w.w;}
void main(){
 vec2 o=a.xy;float seed=a.z,rot=0.,lift=0.,L=0.;
 if(YARD<.5){
  float swell=sin(o.x*.34+T*.42)*sin(o.y*.29-T*.31+seed*.5);lift=.16*swell+.10*(seed-.5);
  float dm=length(o-M.xy);lift+=M.z*1.05*exp(-dm*dm*.16);
  float l0,l1,l2;lift+=.75*(wave(W0,o,l0)+wave(W1,o,l1)+wave(W2,o,l2));
  float per=9.+8.*b.x,c=mod(T+b.y*per,per)/per;            // each pod's own life: boot, run, stop
  float on=step(b.z,.09+.20*smoothstep(-2.,7.,o.x-o.y*.35));L=on*smoothstep(0.,.10,c)*(1.-smoothstep(.86,.90,c));
  L=max(L,max(l0,max(l1,l2)));L=max(L,M.z*smoothstep(2.1,.9,dm));
  float hd=length(o-HERO.xy);if(hd<.1){L=HERO.z;lift=.95+.05*sin(T*.8);}else lift-=.5*exp(-hd*hd*.5)*step(.01,HERO.z);
 }else{
  float z=mod(a.y+T*b.x,LEN)-4.;o=vec2(a.x,-z);rot=1.;lift=.10+.05*sin(T*1.3+seed*40.);L=step(b.z,.58)*clamp(1.4-.9*fract(seed*7.+T*.05),.0,1.);
 }
 vec3 q=p*vec3(1.,b.w,1.),m=n;vm=p.xz*44.+vec2(48.,32.);vtop=n.y;
 if(rot>.5){q=vec3(q.z,q.y,-q.x);m=vec3(n.z,n.y,-n.x);}
 q.xz+=o;q.y+=lift;if(FLIP>.5){q.y=-q.y-.02;m.y=-m.y;}
 vn=m;vw=q;vl=L;vs=seed;vk=p.y;gl_Position=VP*vec4(q,1.);}`;
const FS = `precision highp float;
uniform vec3 EYE,FOG;uniform float YARD,FLIP,T,GAIN;uniform vec3 SIG;
varying vec3 vn,vw;varying vec2 vm;varying float vl,vk,vs;varying float vtop;` + LIGHT + `
float seg(vec2 p,vec2 a,vec2 b){vec2 q=p-a,d=b-a;return length(q-d*sat(dot(q,d)/dot(d,d)));}
float pod(vec2 p){float y=abs(p.y-32.);return max(max(10.-p.x,y-22.),dot(vec2(p.x-86.,y),vec2(.7234,.6904)));}
float box(vec2 p,float x){vec2 d=abs(p-vec2(x,32.))-vec2(3.3,13.3);return length(max(d,0.))+min(max(d.x,d.y),0.);}
float chev(vec2 p){p.y=32.+abs(p.y-32.);return seg(p,vec2(63.,42.),vec2(72.,32.))-3.3;}
void main(){
 vec3 N=normalize(vn),V=normalize(EYE-vw),R=reflect(-V,N);float dist=length(EYE-vw);
 float nv=sat(dot(N,V)),fr=pow(1.-nv,5.),top=step(.9,vtop);
 float d=pod(vm),aa=max(fwidth(d),.02);
 float frame=top*(1.-smoothstep(3.4-aa,3.4+aa,abs(d)));
 float brushed=(h1(floor(vm.y*9.)+vs*91.)-.5)*.05;
 float rough=mix(.42,.10,top*(1.-frame));
 vec3 N2=normalize(N+vec3(0.,0.,brushed*top*frame));R=reflect(-V,N2);
 vec3 env=studio(R,rough);
 vec3 f0=mix(vec3(.10,.105,.115),vec3(.62,.64,.68),frame*.55);
 float sweep=YARD>.5?0.:exp(-pow((vw.x*.8-vw.z*.6-mod(T*2.1,46.)+20.)*.42,2.));f0*=1.+sweep*1.5*frame+sweep*.8*(1.-top);
 vec3 c=env*(f0+(1.-f0)*fr*.75);
 c+=vec3(.010,.011,.013)*(1.-top);
 float ao=mix(sat(.18+vk*1.25+.25),1.,top);c*=ao;
 float fog=exp(-pow(dist*FOG.x,FOG.y)),far=YARD>.5?mix(fog,1.,.55)*exp(-dist*.012):fog;c*=fog;
 // the light: three bars and a chevron, one after another
 float b0=box(vm,24.),b1=box(vm,37.),b2=box(vm,50.),b3=chev(vm);
 vec4 on=smoothstep(vec4(.02,.27,.52,.77),vec4(.20,.45,.70,.95),vec4(vl));
 vec4 bd=vec4(b0,b1,b2,b3),core=1.-smoothstep(vec4(-aa),vec4(aa),bd),gl=exp(-max(bd,0.)*vec4(.20));
 float inside=step(d,-3.2);
 float lit=dot(core,on),glow=dot(gl,on);
 float slot=max(max(core.x,core.y),max(core.z,core.w));
 c=mix(c,c*.35+.012,top*slot*(1.-sat(lit)));
 vec3 hot=mix(SIG,vec3(1.),.80);
 c+=far*top*(hot*lit*1.4+SIG*glow*(.13+.20*glow)*(.30+.70*inside));
 c+=fog*SIG*(1.-top)*vl*.05*sat(vk*2.+.6);
 
 if(FLIP>.5)c*=.42*exp(vw.y*1.5);
 c*=GAIN;c=c/(1.+c*.22);c+=(h2(gl_FragCoord.xy+T)-.5)/200.;
 gl_FragColor=vec4(pow(max(c,0.),vec3(.87)),1.);}`;
const BVS = `attribute vec3 p;varying vec2 v;void main(){v=p.xy;gl_Position=vec4(p.xy,.9999,1.);}`;
// behind the footer: the floor, its lanes and the light they run to
const BFS = `precision highp float;varying vec2 v;uniform vec3 EYE,SIG,FOG;uniform mat4 INV;uniform float T,YARD,LANE;uniform vec2 S;` + LIGHT + `
void main(){vec3 c=vec3(.0314,.0353,.0392);
 if(YARD>.5){vec4 f=INV*vec4(v,1.,1.),g=INV*vec4(v,-1.,1.);vec3 dir=normalize(f.xyz/f.w-g.xyz/g.w);
  float hz=dir.y;float x=dir.x/max(-dir.z,.05);
  float glow=exp(-abs(hz)*70.)*exp(-x*x*6.),wide=exp(-abs(hz)*9.)*exp(-x*x*5.);
  c+=mix(SIG,vec3(1.),.80)*glow*1.1+SIG*wide*.13;
  if(hz<-.004){float t=-EYE.y/dir.y;vec3 w=EYE+dir*t;float fog=exp(-pow(t*FOG.x,FOG.y));
   float lx=abs(fract(w.x/LANE)-.5)*LANE;float px=t*.0016;       // hairlines between lanes, wider than a pixel at any distance
   float line=smoothstep(.016+px,.0,abs(lx-LANE*.5+.0));float id=floor(w.x/LANE+.5);
   float run=fract(w.z*.045+T*(.30+.16*h1(id))+h1(id+7.));float pulse=exp(-run*9.);
   c+=(vec3(.16)+mix(SIG,vec3(1.),.6)*pulse*1.5)*line*fog;
   c+=mix(SIG,vec3(1.),.5)*exp(-w.x*w.x*.035)*exp(-t*.02)*.035;}
 }
 c+=(h2(gl_FragCoord.xy+T)-.5)/220.;gl_FragColor=vec4(c,1.);}`;

/* ---- the body: the logo's outline, pushed up and bevelled ---- */
function body() {
  const out = (g) => { // the outline moved out by g, with small rounded corners
    const k = g / .7234, L = 10 - g, y = 22 + g, tip = 86 + k, sx = tip - y * .6904 / .7234; const P = [[L, -y], [sx, -y], [tip, 0], [sx, y], [L, y]], o = [], r = 2.2;
    P.forEach((c, i) => { const a = P[(i + 4) % 5], b = P[(i + 1) % 5], u = (q) => { const l = Math.hypot(q[0] - c[0], q[1] - c[1]); return [(q[0] - c[0]) / l, (q[1] - c[1]) / l]; }, A = u(a), B = u(b); for (let k = 0; k <= 3; k++) { const t = k / 3, w0 = (1 - t) * (1 - t), w2 = t * t; o.push([c[0] + A[0] * r * w0 + B[0] * r * w2, c[1] + A[1] * r * w0 + B[1] * r * w2]); } });
    return o.map(([x, z]) => [(x - 48) * UNIT, z * UNIT]);
  };
  const A = out(5.6), B = out(4.5), V = [], n = A.length, H = .5, bev = .035, tri = (...v) => v.forEach(x => V.push(...x));
  const cen = [(40 - 48) * UNIT, H, 0, 0, 1, 0];
  for (let i = 0; i < n; i++) {
    const j = (i + 1) % n, a = A[i], b = A[j], c = B[i], d = B[j]; let nx = b[1] - a[1], nz = -(b[0] - a[0]); const l = Math.hypot(nx, nz) || 1; nx /= l; nz /= l; const s = Math.SQRT1_2;
    const q = (P, y, N) => [P[0], y, P[1], ...N];
    tri(cen, q(d, H, [0, 1, 0]), q(c, H, [0, 1, 0]));
    const NB = [nx * s, s, nz * s], NS = [nx, 0, nz];
    tri(q(c, H, NB), q(d, H, NB), q(b, H - bev, NB), q(c, H, NB), q(b, H - bev, NB), q(a, H - bev, NB));
    tri(q(a, H - bev, NS), q(b, H - bev, NS), q(b, -.9, NS), q(a, H - bev, NS), q(b, -.9, NS), q(a, -.9, NS));
  }
  return new Float32Array(V);
}
const mul = (a, b) => { const o = new Float32Array(16); for (let c = 0; c < 4; c++) for (let r = 0; r < 4; r++) { let s = 0; for (let k = 0; k < 4; k++) s += a[k * 4 + r] * b[c * 4 + k]; o[c * 4 + r] = s; } return o; };
const sub = (a, b) => [a[0] - b[0], a[1] - b[1], a[2] - b[2]], unit = v => { const l = Math.hypot(...v); return v.map(x => x / l); }, cross = (a, b) => [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]], dot = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
function camera(eye, at, fov, W, H, shift = [0, 0]) {
  const f = 1 / Math.tan(fov / 2), n = .1, r = 160, z = unit(sub(eye, at)), x = unit(cross([0, 1, 0], z)), y = cross(z, x);
  const V = [x[0], y[0], z[0], 0, x[1], y[1], z[1], 0, x[2], y[2], z[2], 0, -dot(x, eye), -dot(y, eye), -dot(z, eye), 1], P = [f * H / W, 0, 0, 0, 0, f, 0, 0, shift[0], shift[1], (r + n) / (n - r), -1, 0, 0, 2 * r * n / (n - r), 0];
  return { VP: mul(P, V), x, y, z, f, eye, asp: W / H, shift };
}
function invert(m) { const r = new Float32Array(16), a = Array.from({ length: 4 }, (_, i) => [m[i], m[4 + i], m[8 + i], m[12 + i], ...[0, 1, 2, 3].map(j => +(i === j))]); for (let i = 0; i < 4; i++) { let p = i; for (let k = i + 1; k < 4; k++) if (Math.abs(a[k][i]) > Math.abs(a[p][i])) p = k; [a[i], a[p]] = [a[p], a[i]]; const d = a[i][i]; a[i] = a[i].map(v => v / d); for (let k = 0; k < 4; k++) if (k !== i) { const f = a[k][i]; a[k] = a[k].map((v, j) => v - f * a[i][j]); } } for (let i = 0; i < 4; i++) for (let j = 0; j < 4; j++) r[j * 4 + i] = a[i][4 + j]; return r; }

export function engine(gl, inst, count) {
  const ext = gl.getExtension('ANGLE_instanced_arrays'); gl.getExtension('OES_standard_derivatives'); if (!ext) throw Error('no instancing');
  const make = (v, f) => { const p = gl.createProgram(); [[gl.VERTEX_SHADER, v], [gl.FRAGMENT_SHADER, f]].forEach(([k, s]) => { const o = gl.createShader(k); gl.shaderSource(o, s); gl.compileShader(o); if (!gl.getShaderParameter(o, gl.COMPILE_STATUS)) throw Error(gl.getShaderInfoLog(o)); gl.attachShader(p, o); }); gl.linkProgram(p); if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw Error(gl.getProgramInfoLog(p)); const u = {}, a = {}; for (let i = gl.getProgramParameter(p, gl.ACTIVE_UNIFORMS); i--;) { const q = gl.getActiveUniform(p, i); u[q.name] = [gl.getUniformLocation(p, q.name), q.type]; } for (const k of ['p', 'n', 'a', 'b']) a[k] = gl.getAttribLocation(p, k); return { p, u, a }; };
  const pod = make(VS, '#extension GL_OES_standard_derivatives:enable\n' + FS), back = make(BVS, BFS), buf = d => { const b = gl.createBuffer(); gl.bindBuffer(gl.ARRAY_BUFFER, b); gl.bufferData(gl.ARRAY_BUFFER, d, gl.STATIC_DRAW); return b; };
  const mesh = body(), mb = buf(mesh), ib = buf(inst), qb = buf(new Float32Array([-1, -1, 0, 3, -1, 0, -1, 3, 0]));
  const set = (P, u) => { gl.useProgram(P.p); for (const k in P.u) { const v = u[k], [l] = P.u[k]; if (v === undefined) continue; if (v.length === 16) gl.uniformMatrix4fv(l, false, v); else if (v.length) gl['uniform' + v.length + 'f'](l, ...v); else gl.uniform1f(l, v); } };
  const at = (P, k, size, stride, off, div) => { const i = P.a[k]; if (i < 0) return; gl.enableVertexAttribArray(i); gl.vertexAttribPointer(i, size, gl.FLOAT, false, stride, off); ext.vertexAttribDivisorANGLE(i, div); };
  return (u, W, H, flip) => {
    gl.viewport(0, 0, W, H); gl.clearColor(.0314, .0353, .0392, 1); gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT); gl.enable(gl.DEPTH_TEST); gl.depthFunc(gl.LEQUAL); gl.disable(gl.CULL_FACE);
    if (u.YARD) { gl.disable(gl.DEPTH_TEST); set(back, u); gl.bindBuffer(gl.ARRAY_BUFFER, qb); at(back, 'p', 3, 0, 0, 0); gl.drawArrays(gl.TRIANGLES, 0, 3); gl.enable(gl.DEPTH_TEST); }
    const draw = F => { set(pod, { ...u, FLIP: F }); gl.bindBuffer(gl.ARRAY_BUFFER, mb); at(pod, 'p', 3, 24, 0, 0); at(pod, 'n', 3, 24, 12, 0); gl.bindBuffer(gl.ARRAY_BUFFER, ib); at(pod, 'a', 4, 32, 0, 1); at(pod, 'b', 4, 32, 16, 1); ext.drawArraysInstancedANGLE(gl.TRIANGLES, 0, mesh.length / 6, count); };
    if (flip) { gl.enable(gl.BLEND); gl.blendFunc(gl.ONE, gl.ONE); draw(1); gl.disable(gl.BLEND); gl.clear(gl.DEPTH_BUFFER_BIT); }
    draw(0);
  };
}
const random = seed => () => (seed = seed * 16807 % 2147483647) / 2147483647;
const SIG = [.10, .46, 1];

/* ---- the opening: a wall of pods. s is how far the page has scrolled through it, 0 to 1 ---- */
export const FIELD = (() => { const r = random(41), I = [], X = 2.12, Z = 1.32; for (let j = -17; j <= 11; j++) for (let i = -13; i <= 13; i++) I.push((i + (j & 1) * .5) * X, j * Z, r(), 0, r(), r(), r(), 1); return { data: new Float32Array(I), n: I.length / 8, X, Z }; })();
export function fieldView(t, W, H, s, m = { x: 0, y: 0, k: 0 }, waves = [], hero = 1) {
  const tall = W < H, e = s * s * (3 - 2 * s), mix = (a, b) => a + (b - a) * e;
  const target = tall ? [mix(.2, 0), .4, mix(-1.2, 0)] : [mix(-1.7, -1.35), mix(.2, .5), mix(-.9, .05)], dist = mix(tall ? 13 : 11.6, tall ? 7 : 5.2), yaw = mix(-.52, -.30) + Math.sin(t * .11) * .02 + (m.px || 0) * .03, pitch = mix(.70, .92) + (m.py || 0) * .02;
  const eye = [target[0] + Math.sin(yaw) * Math.cos(pitch) * dist, target[1] + Math.sin(pitch) * dist, target[2] + Math.cos(yaw) * Math.cos(pitch) * dist], cam = camera(eye, target, .62, W, H), w = i => { const q = waves[i]; return q ? [q.x, q.z, q.t, 1] : [0, 0, 99, 0]; };
  return { cam, u: { VP: cam.VP, EYE: eye, T: t, YARD: 0, LEN: 1, M: [m.x, m.y, m.k], W0: w(0), W1: w(1), W2: w(2), HERO: [0, 0, hero], FOG: [.052, 3.2, 0], SIG, GAIN: 1.12 } };
}
export function ground(cam, nx, ny) { const { x, y, z, f, eye, asp } = cam, d = [0, 1, 2].map(i => x[i] * nx * asp / f + y[i] * ny / f - z[i]), k = (.5 - eye[1]) / d[1]; return k > 0 ? [eye[0] + d[0] * k, eye[2] + d[2] * k] : null; }

/* ---- the footer: lanes of pods running to the light ---- */
export const YARD = (() => { const r = random(97), I = [], LANE = 1.5, LEN = 84, N = 13; for (let l = -N; l <= N; l++) { const v = 2.4 + r() * 3.6, q = 10 + Math.floor(r() * 6); const z0 = r() * 6; for (let k = 0; k < q; k++) I.push((l + .5) * LANE, z0 + (k + r() * .55) * LEN / q, r(), 0, v, r(), r(), .34); } return { data: new Float32Array(I), n: I.length / 8, LANE, LEN }; })();
export function yardView(t, W, H, px = 0) {
  const tall = W < H * 1.1, eye = [px * .6, tall ? 5.4 : 4.3, 3.4], at = [px * .1, 0, tall ? -7 : -8.2], cam = camera(eye, at, tall ? .98 : .70, W, H, [0, .16]);
  return { cam, u: { VP: cam.VP, INV: invert(cam.VP), EYE: eye, T: t, YARD: 1, LANE: YARD.LANE, LEN: YARD.LEN, M: [0, 0, 0], W0: [0, 0, 99, 0], W1: [0, 0, 99, 0], W2: [0, 0, 99, 0], HERO: [0, 0, 0], FOG: [.030, 2.2, 0], SIG, GAIN: 1.1, S: [W, H] } };
}

/* ---- the same scenes without WebGL: each pod as a few flat shapes, far ones first ---- */
const RING = (g => { const k = g / .7234, y = 22 + g, tip = 86 + k, sx = tip - y * .6904 / .7234; return [[10 - g, -y], [sx, -y], [tip, 0], [sx, y], [10 - g, y]]; }), OUTER = RING(5), INNER = RING(-3.4), BAR = x => [[x - 3.3, -13.3], [x + 3.3, -13.3], [x + 3.3, 13.3], [x - 3.3, 13.3]], MARKS = [BAR(24), BAR(37), BAR(50), [[60.6, -12.3], [65.4, -12.3], [76.4, 0], [65.4, 12.3], [60.6, 12.3], [60.6, 7.7], [67.2, 0], [60.6, -7.7]]];
const clip01 = x => Math.min(1, Math.max(0, x)), soft = (a, b, x) => { const k = clip01((x - a) / (b - a)); return k * k * (3 - 2 * k); }, frac = x => x - Math.floor(x), wrap = (a, b) => a - b * Math.floor(a / b), noise = n => frac(Math.sin(n * 127.1) * 43758.5453);
export function flat(g, set, { cam, u }, W, H) {
  const yard = !!u.YARD, T = u.T, m = u.VP, D = set.data, list = [], far = [FOGK(u, 0), 1], put = (x, y, z) => { const w = m[3] * x + m[7] * y + m[11] * z + m[15]; return [(1 + (m[0] * x + m[4] * y + m[8] * z + m[12]) / w) * W / 2, (1 - (m[1] * x + m[5] * y + m[9] * z + m[13]) / w) * H / 2, w]; };
  const shape = (P, fill) => { g.fillStyle = fill; g.beginPath(); P.forEach((q, i) => i ? g.lineTo(q[0], q[1]) : g.moveTo(q[0], q[1])); g.closePath(); g.fill(); }, grey = (v, a = 0) => `rgb(${8 + v * far[1] | 0} ${9 + v * far[1] | 0} ${10 + (v + a) * far[1] | 0})`;
  g.fillStyle = '#08090a'; g.fillRect(0, 0, W, H);
  if (yard) {
    const hz = put(0, 0, -900)[1], glow = g.createRadialGradient(W / 2, 0, 0, W / 2, 0, W * .42); glow.addColorStop(0, 'rgb(214 233 255 / .85)'); glow.addColorStop(.3, 'rgb(90 160 255 / .34)'); glow.addColorStop(1, 'rgb(26 117 255 / 0)');
    for (const [k, a] of [[.014, 1], [.16, .3]]) { g.save(); g.globalAlpha = a; g.translate(0, hz); g.scale(1, k); g.fillStyle = glow; g.fillRect(0, -W / 2, W, W); g.restore(); }
    for (let l = -13; l <= 13; l++) { const x = l * u.LANE, a = put(x, 0, -.4), b = put(x, 0, -70), run = frac(T * (.30 + .16 * noise(l)) + noise(l + 7)), z = -70 * run; g.lineWidth = Math.max(1, W / 1100); g.strokeStyle = 'rgb(255 255 255 / .13)'; g.beginPath(); g.moveTo(a[0], a[1]); g.lineTo(b[0], b[1]); g.stroke(); const c = put(x, 0, z), d = put(x, 0, Math.min(-.4, z + 5)); g.lineWidth *= 1.6; g.strokeStyle = `rgb(190 220 255 / ${(.8 * (1 - run)).toFixed(2)})`; g.beginPath(); g.moveTo(c[0], c[1]); g.lineTo(d[0], d[1]); g.stroke(); }
  }
  for (let i = 0; i < D.length; i += 8) {
    let x = D[i], z = D[i + 1], y = 0, L = 0; const seed = D[i + 2], v = D[i + 4], b1 = D[i + 5], b2 = D[i + 6];
    if (yard) { z = 4 - wrap(z + T * v, u.LEN); y = .10 + .05 * Math.sin(T * 1.3 + seed * 40); L = b2 <= .58 ? clip01(1.4 - .9 * frac(seed * 7 + T * .05)) : 0; }
    else {
      y = .16 * Math.sin(x * .34 + T * .42) * Math.sin(z * .29 - T * .31 + seed * .5) + .1 * (seed - .5); const per = 9 + 8 * v, c = wrap(T + b1 * per, per) / per; L = b2 >= .09 + .2 * soft(-2, 7, x - z * .35) ? soft(0, .1, c) * (1 - soft(.86, .9, c)) : 0;
      const dm = Math.hypot(x - u.M[0], z - u.M[1]); y += u.M[2] * 1.05 * Math.exp(-dm * dm * .16); L = Math.max(L, u.M[2] * soft(2.1, .9, dm));
      for (const w of [u.W0, u.W1, u.W2]) if (w[3]) { const d = Math.hypot(x - w[0], z - w[1]), r = w[2] * 9; y += .75 * Math.exp(-(((d - r) * .62) ** 2)) * Math.exp(-w[2] * .55); if (d <= r) L = Math.max(L, soft(7.5, 5, w[2] - d / 9)); }
      const hd = Math.hypot(x, z); if (hd < .1 && u.HERO[2]) { L = u.HERO[2]; y = .95 + .05 * Math.sin(T * .8); }
    }
    const q = put(x, y + .3, z); if (q[2] < 1.2 || q[0] < -W * .25 || q[0] > W * 1.25 || q[1] < -H * .3 || q[1] > H * 1.5) continue; list.push([q[2], x, y, z, L]);
  }
  list.sort((a, b) => b[0] - a[0]);
  for (const [w, x, y, z, L] of list) {
    far[1] = FOGK(u, w); if (far[1] < .02) continue;
    const s = yard ? .34 : 1, at = h => ([px, pz]) => { const a = (px - 48) * UNIT, b = pz * UNIT; return yard ? put(x + b, y + h * s, z - a) : put(x + a, y + h, z + b); }, top = OUTER.map(at(.5)), low = OUTER.map(at(-.9));
    top.forEach((p, i) => { const j = (i + 1) % 5, n = top[j], area = (n[0] - p[0]) * (low[i][1] - p[1]) - (n[1] - p[1]) * (low[i][0] - p[0]); if (area < 0) shape([p, n, low[j], low[i]], grey(7 + i * 2, L * 14)); });
    shape(top, grey(yard ? 92 : 84)); shape(INNER.map(at(.5)), grey(13, L * 34)); if (w > 60) continue;
    MARKS.forEach((M, i) => { const on = soft(.02 + i * .25, .20 + i * .25, L), P = M.map(at(.5)); if (on > .02 && w < 26) { g.lineJoin = 'round'; g.lineWidth = W * .012 * 10 / w; shape(P, '#000'); g.strokeStyle = `rgb(40 126 255 / ${(.34 * on * far[1]).toFixed(3)})`; g.stroke(); } shape(P, on > .02 ? `rgb(${8 + 218 * on * far[1] | 0} ${9 + 232 * on * far[1] | 0} ${10 + 245 * on * far[1] | 0})` : grey(5)); });
  }
}
function FOGK(u, d) { const f = Math.exp(-((d * u.FOG[0]) ** u.FOG[1])); return u.YARD ? (f * .45 + .55) * Math.exp(-d * .012) * f ** .35 : f; }

/* ---- putting a scene on the page ---- */
export function stage(box, kind, { calm, fine, progress = () => 0, tell = () => {} }) {
  let cv = box.querySelector('canvas'), seen = false; const set = kind === 'yard' ? YARD : FIELD, me = { on: false, seen: false, frames: 0, kick() {}, draw() {} }; let gl, paint, W = 0, H = 0, dpr = 1, lean = 1, slow = 0, t = kind === 'yard' ? 20 : 3.2, last = 0, raf = 0, cam = null, hold = 0;
  const m = { x: 0, y: 0, k: 0, want: 0, tx: 0, ty: 0, px: 0, py: 0, qx: 0, qy: 0 }, waves = [];
  const size = () => { const r = box.getBoundingClientRect(); if (!r.width || !r.height) return; dpr = Math.min(devicePixelRatio || 1, r.width < 800 ? 1.75 : 1.6) * lean; W = Math.round(r.width * dpr); H = Math.round(r.height * dpr); cv.width = W; cv.height = H; };
  me.draw = () => { if (!paint || !W) return; const v = kind === 'yard' ? yardView(t, W, H, m.px) : fieldView(t, W, H, progress(), m, waves, me.hero ?? 1); cam = v.cam; paint(v.u, W, H, kind === 'yard'); };
  const loop = now => { raf = 0; if (!me.on || calm.matches) return; me.frames++; const dt = Math.min(.05, (now - last) / 1000 || .016); last = now; if (dt > .034) { if (++slow > 40 && lean > .5) { lean *= .78; slow = 0; size(); } } else slow = Math.max(0, slow - .5);
    t += dt; m.k += (m.want - m.k) * Math.min(1, dt * 5); m.x += (m.tx - m.x) * Math.min(1, dt * 9); m.y += (m.ty - m.y) * Math.min(1, dt * 9); m.px += (m.qx - m.px) * dt * 3; m.py += (m.qy - m.py) * dt * 3; for (const w of waves) w.t += dt; while (waves.length && waves[0].t > 9) waves.shift(); me.draw(); raf = requestAnimationFrame(loop); };
  const run = () => { if (!raf && me.on && !calm.matches) { last = performance.now(); raf = requestAnimationFrame(loop); } };
  me.kick = (x = 0, z = 0) => { waves.push({ x, z, t: 0 }); if (waves.length > 3) waves.shift(); if (calm.matches) { waves[waves.length - 1].t = 2; me.draw(); } };
  me.point = e => { const r = box.getBoundingClientRect(), nx = (e.clientX - r.left) / r.width * 2 - 1, ny = 1 - (e.clientY - r.top) / r.height * 2; return cam && ground(cam, nx, ny); };
  // Starting takes two things, in either order: the scene is ready, and it is on screen.
  const sync = () => { me.seen = seen; me.on = seen && !!paint; run(); }, ready = (p, how = 'webgl') => { paint = p; box.dataset.drawn = how; tell(); size(); me.draw(); box.classList.add('live'); sync(); };
  const plain = why => { box.dataset.why = why; if (gl) { const n = cv.cloneNode(false); cv.replaceWith(n); cv = n; gl = null; } const g = cv.getContext('2d'); if (g) { lean = .8; ready((u, w, h) => flat(g, set, { cam, u }, w, h), 'flat'); } };
  let begun = false; const begin = () => {
    if (begun) return; begun = true; new ResizeObserver(() => { size(); me.draw(); }).observe(box);
    try { gl = cv.getContext('webgl', { alpha: false, antialias: true, powerPreference: 'low-power' }); if (!gl) return plain('no WebGL here'); ready(engine(gl, set.data, set.n)); } catch (e) { console.warn('Drawing this scene without WebGL.', e); return plain(e.message); }
    cv.addEventListener('webglcontextlost', e => { e.preventDefault(); paint = null; box.classList.remove('live'); sync(); setTimeout(() => { if (!paint) plain('the graphics were taken away'); }, 1500); });
    cv.addEventListener('webglcontextrestored', () => { if (!gl) return; try { ready(engine(gl, set.data, set.n)); } catch (e) { plain(e.message); } });
  };
  new IntersectionObserver(es => es.forEach(e => { if (e.isIntersecting) begin(); }), { rootMargin: '700px' }).observe(box);
  new IntersectionObserver(es => es.forEach(e => { seen = e.isIntersecting; if (seen) begin(); sync(); })).observe(box);
  if (fine.matches) box.parentElement.addEventListener('pointermove', e => { const p = me.point(e); m.qx = e.clientX / innerWidth * 2 - 1; m.qy = e.clientY / innerHeight * 2 - 1; if (p && kind !== 'yard') { m.tx = p[0]; m.ty = p[1]; if (m.k < .02) { m.x = p[0]; m.y = p[1]; } m.want = 1; } }, { passive: true }), box.parentElement.addEventListener('pointerleave', () => { m.want = 0; });
  calm.addEventListener?.('change', () => { run(); me.draw(); }); return me;
}
