/* What the page shows. Every figure comes from landing/benchmarks (runs of 20 Nov to 15 Dec 2026); change them there first. */
export const RIVALS = [
  { name: 'OrbStack', rows: [
    ['Edit, build and test', 'Go, npm, an image build and Postgres', 5.65, 22.55, '5.65 s', '22.55 s', '4.0×'],
    ['Postgres in a test', 'Testcontainers, with cleanup', 863, 2782, '863 ms', '2,782 ms', '3.2×'],
    ['List a shared folder', '100 files on the Mac, read from Linux', 6.98, 77.28, '6.98 µs', '77.28 µs', '11×']] },
  { name: 'Docker Desktop', rows: [
    ['Ten containers at once', 'Created, started, stopped and removed', 293, 2620, '293 ms', '2,620 ms', '8.9×'],
    ['Run a command inside', 'docker exec on a running container', 3.08, 19.6, '3.08 ms', '19.6 ms', '6.4×'],
    ['Start a container', 'alpine:3.20', 37.8, 69.6, '37.8 ms', '69.6 ms', '1.8×']] },
  { name: 'Apple’s own VMs', rows: [
    ['Start a throwaway sandbox', 'Its own kernel, idle Mac', 171.7, 348.3, '172 ms', '348 ms', '2.0×'],
    ['The same, on a busy Mac', 'With CI jobs running beside it', 601, 879.7, '601 ms', '880 ms', '1.5×']] },
  { name: 'Stock kind', rows: [
    ['Kubernetes, ready to use', 'One node, with micropod kind', 12.72, 25.9, '12.7 s', '25.9 s', '2.0×']] }];
export const BEHIND = [
  ['OrbStack', 'moves data between containers about 12% faster while 32 compilers run, and answers tiny in-guest requests in about half the time.'],
  ['OrbStack and Colima', 'use less processor with an idle stock kind cluster: 10.9% and 12.9% of a core, against 16.9%.'],
  ['Docker Desktop', 'adds two workers to a kind cluster in 8.6 s, against 10.7 s.'],
  ['Heavy Intel builds', 'ran 11 to 13 times slower than native ones, because Micropod uses QEMU and stays clear of Rosetta.'],
  ['Disks under heavy syncing', 'can still hold up a single write for 111 to 138 ms, and network upload is no faster than in version 0.20.']];
// a line starting with $ is typed; ok lines get a blue mark
export const TERM = [
  ['run', ['# The commands you know, on Micropod', '$ docker run --rm alpine:3.20 uname -rs', 'Linux 7.3.5-micropod-cc', '', '$ docker run -d --name web -p 8080:80 nginx:alpine', '$ docker ps --format "{{.Names}}  {{.Status}}"', 'web  Up 1 second', '', '$ docker run --rm --platform linux/amd64 ubuntu:24.04 uname -m', 'x86_64']],
  ['compose', ['# Your compose file, unchanged', '$ docker compose up -d', '> Network shop_default  Created', '> Volume shop_pgdata    Created', '> Container shop-db-1    Healthy', '> Container shop-cache-1 Started', '> Container shop-api-1   Started', '', '$ docker compose ps --services', 'api', 'cache', 'db']],
  ['build', ['# BuildKit v0.34.1 is built in', '$ docker buildx build -t api:dev --secret id=npmrc,src=.npmrc .', '> [build 1/4] FROM golang:1.27.4', '> [build 2/4] COPY go.mod go.sum ./', '> [build 3/4] RUN go mod download   CACHED', '> [build 4/4] RUN go build -o /api', '> exporting to image', '', '# Caches, secrets, SSH and multi-arch all work', '$ docker images api', 'api  dev']],
  ['test', ['# Testcontainers, with real Ryuk cleanup', '$ go test ./internal/store/...', '> Creating container for image postgres:16', '> Container is ready', 'ok  shop/internal/store', '', '# Nothing left behind', '$ docker ps -q | wc -l', '0']],
  ['kind', ['# A tuned cluster on the same engine', '$ micropod kind create ci-k3s', '> ready ci-k3s 12.7s idle_cpu=8.8% rss=409MiB', '', '# Stock kind works too', '$ kind create cluster', '$ kubectl get nodes', 'kind-control-plane  Ready']]];
export const CODE = [
  ['Go', `client := micropod.NewClient("http://localhost:45454",
    micropod.WithRetry(micropod.DefaultRetryPolicy()),
    micropod.WithTimeout(30*time.Second),
    micropod.WithOTel(),
)

resp, err := client.ListContainers(ctx,
    connect.NewRequest(&micropodv1.Empty{}))`],
  ['TypeScript', `import { createMicropodClient } from "@micropod/sdk";

const client = createMicropodClient("http://localhost:45454", {
  retry: { maxAttempts: 3 },
  timeoutMs: 10_000,
  otel: true,
});`],
  ['Swift', `import MicropodSDK

let client = MicropodClient(
    baseURL: URL(string: "http://localhost:45454")!)
let ref = try await client.run(.with { $0.image = "alpine:3.20" })

for try await chunk in client.streamLogs(.with { $0.id = ref.id }) {
    print(String(data: chunk.data, encoding: .utf8) ?? "")
}`],
  ['REST', `# The same API, with nothing to install
curl http://127.0.0.1:45454/health

# Cache use and health
curl http://127.0.0.1:45454/v1/caches

# Prometheus metrics
curl http://127.0.0.1:45454/metrics`]];
export const POSTS = [
  ['async-virtio-blk-flush-and-v0242-telemetry', 'Keeping reads fast while eight writers sync', '15 December 2026'],
  ['hvf-everyday-docker-and-wave2-engine', 'Two milliseconds to create a container', '12 December 2026'],
  ['why-micropod-on-mac', 'Why one native engine for all of it', '11 December 2026'],
  ['sub-100ms-linux-vms-and-vmm-optimizations', 'Getting Linux to boot in under 100 ms', '10 December 2026'],
  ['kind-and-docker-in-docker-on-a-shared-engine', 'kind and Docker in Docker on one engine', '3 December 2026'],
  ['hvf-engine-1000-containers', 'A thousand live containers on one Mac', 'Benchmark notes']];
