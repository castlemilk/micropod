// testcontainers-node's basic flows against DOCKER_HOST (or the socket at
// /var/run/docker.sock): the Ryuk reaper, wait strategies, a mapped port,
// a logs consumer, a file copied in and out and exec. Prints one
// "name<TAB>ok|fail<TAB>detail" line each; exit status 1 when any failed.
import { GenericContainer, Wait } from "testcontainers";
import net from "node:net";

let failed = false;
const report = (name, err, detail = "") => {
  if (err) {
    failed = true;
    console.log(`${name}\tfail\t${String(err?.message ?? err).replace(/\s+/g, " ").slice(0, 400)}`);
  } else console.log(`${name}\tok\t${detail}`);
};
const step = async (name, fn) => {
  try { const d = await fn(); report(name, null, d ?? ""); return d; } catch (e) { report(name, e); return undefined; }
};
const reachPorts = process.env.TC_PORTS !== "skip";

const seen = [];
const redis = await step("start.redis", () =>
  new GenericContainer("redis:7-alpine")
    .withExposedPorts(6379)
    .withLabels({ sweep: "tc-node" })
    .withCopyContentToContainer([{ content: "copied-in\n", target: "/tmp/in.txt" }])
    .withLogConsumer((stream) => stream.on("data", (line) => seen.push(String(line))))
    .withWaitStrategy(Wait.forLogMessage("Ready to accept connections"))
    .start());
if (redis) {
  await step("mapped-port", async () => `${redis.getHost()}:${redis.getMappedPort(6379)}`);
  if (reachPorts) {
    await step("mapped-port.dial", () => new Promise((resolve, reject) => {
      const s = net.connect(redis.getMappedPort(6379), redis.getHost(), () => s.write("PING\r\n"));
      s.setTimeout(5000, () => { s.destroy(); reject(new Error("timeout")); });
      s.on("data", (b) => { s.end(); String(b).startsWith("+PONG") ? resolve("") : reject(new Error(`answered ${b}`)); });
      s.on("error", reject);
    }));
  }
  await step("exec", async () => {
    const r = await redis.exec(["redis-cli", "ping"]);
    if (r.exitCode !== 0 || !r.output.includes("PONG")) throw new Error(`exit ${r.exitCode} ${r.output}`);
  });
  await step("copy-file", async () => {
    const r = await redis.exec(["cat", "/tmp/in.txt"]);
    if (r.output !== "copied-in\n") throw new Error(`read ${JSON.stringify(r.output)}`);
  });
  await step("copy-archive-out", async () => {
    const stream = await redis.copyArchiveFromContainer("/tmp/in.txt");
    let n = 0;
    for await (const chunk of stream) n += chunk.length;
    if (n === 0) throw new Error("empty archive");
  });
  await step("log-consumer", async () => {
    await new Promise((r) => setTimeout(r, 300));
    if (!seen.join("").includes("Ready to accept connections")) throw new Error(`saw ${seen.join("").slice(0, 200)}`);
  });
  await step("logs", async () => {
    const stream = await redis.logs({ tail: 5 });
    let text = "";
    await new Promise((resolve) => { stream.on("data", (d) => (text += d)); stream.on("end", resolve); setTimeout(resolve, 1500); });
    if (!text.includes("Ready")) throw new Error(`logs ${text.slice(0, 200)}`);
  });
}
await step("wait.health", () =>
  new GenericContainer("redis:7-alpine")
    .withLabels({ sweep: "tc-node" })
    .withHealthCheck({ test: ["CMD", "redis-cli", "ping"], interval: 1000, timeout: 2000, retries: 10 })
    .withWaitStrategy(Wait.forHealthCheck())
    .start());
await step("wait.shell", () =>
  new GenericContainer("alpine:3.20")
    .withLabels({ sweep: "tc-node" })
    .withCommand(["sh", "-c", "sleep 1; touch /ready; sleep 300"])
    .withWaitStrategy(Wait.forSuccessfulCommand("test -f /ready"))
    .start());
if (reachPorts) {
  await step("wait.http", () =>
    new GenericContainer("nginx:alpine")
      .withExposedPorts(80)
      .withLabels({ sweep: "tc-node" })
      .withWaitStrategy(Wait.forHttp("/", 80))
      .start());
}
if (redis) await step("stop", () => redis.stop());
process.exit(failed ? 1 : 0);
