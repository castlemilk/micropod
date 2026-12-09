# Disruptive rig upgrades

`micropod update apply --disruptive` replaces Micropod on a CI rig in one
operation: the desktop app (or a headless `~/.micropod/current` root) with
its CLI and MCP, the retained docker-shim and shared-fs services, the Connect
API (`dev.micropod.api`), and the HVF engine payload, which it activates
even while containers run. Jobs on the host may be interrupted. The guarded
Sparkle path ([updater-admission.md](updater-admission.md)) stays the default
for desktops; nothing about it changes unless a host opts in.

Two parts are opt-in since 0.14.5: the drain (`--drain`, `--drain-timeout`
or `--drain-socket`; without one the upgrade runs as if
`--already-drained` were given) and the smoke container (`--smoke-image`).
On a Cuttlefish rig, `cuttle micropod upgrade` drains the rig itself and
then runs `micropod update apply --disruptive --already-drained`.

The upgrade itself never touches the root runtime helper, the dedicated API
or the Apple runtime. When the dedicated runtime is in use, the upgrade still
replaces the user-level components and says so in its result and in
`UpdateState.reason`. Once the upgrade completes, the root helper updates the
dedicated runtime to the new app's release in its own coordinated operation
([runtime-component-update.md](runtime-component-update.md)). `apply` follows
it, and exits 0 only when both complete.

## Policy per host

`micropod update policy disruptive` makes plain `micropod update apply` take
this path and stops the app from installing Sparkle updates by itself (its
informational checks continue). `micropod update policy guarded` restores the
default. The policy lives in `~/.micropod/rig-upgrade/policy.json`.

## Staging

`micropod update stage`, or the first step of `apply`, runs before anything is
disrupted. The newest release on the configured channel (`--channel`, else the
app's saved channel; `--feed` or `MICROPOD_UPDATE_FEED` override the URL,
never the key) is downloaded and checked against the feed's length and the
release EdDSA key. It is unpacked from its disk image, and its `Micropod.app`
must carry Micropod's sealed Developer ID signature and the version and source
revision the feed declares (`micropodSourceRevision` is required). The bundle
lands in `~/.micropod/releases/<version>-<revision>/` with a `staged.json`
marker, and `UpdateState` reports `KIND_STAGED`. Every network and
verification failure happens here. When `apply` then cannot resolve the
release (no network), it applies the newest staged release that is newer
than the installed app, provided it is the `--version` asked for, if one was.
A `--manifest` given without `--version` matches nothing staged.

The installed app need not declare its revision. Apps before 0.13 shipped
without `MicropodSourceRevision`. The journal records such an app's
revision as `unknown`, adds a note saying so, and identifies the app by its
version, build and main executable digest, so resume and rollback recognise
exactly that bundle. It is kept as `releases/<version>-unknown/`. A
revision that is declared but malformed is still refused.

No updater floor applies. `minimumUpdateVersion` names the oldest app whose
Sparkle updater keeps workloads running across its own replacement. This
path stops the workloads and never runs the installed app's updater, so a
0.12.x app is replaced directly.

## Refusals and exit status

`apply --disruptive` exits 0 when the upgrade completed or there was nothing
to do, 3 when it was refused and nothing changed, and 1 otherwise (rolled
back, recovery required, or failed).

Every refusal leaves a terminal `refused` journal naming the target:
refusals by `prepare` or the drain as before, and failures before `prepare`
recorded anything (resolving the release, reading the installed app,
staging, an unavailable helper). A supervisor that reads the journal always
finds an outcome for its target. A refusal never overwrites a journal that
is unfinished or unreadable, and never one an engine holds: that journal
stays the record, and the command still exits 3.

## Phases

The upgrade is journaled in `~/.micropod/rig-upgrade/journal.json` (fsynced
before every step) under a kernel lock that only a running engine holds.

| Phase | What happens | Changed so far |
| --- | --- | --- |
| `prepared` | Refuses on any of the conditions below. Then copies the staged bundle to a service payload. Saves every file it will replace into `ops/<operation>/previous/` and the new versions into `ops/<operation>/new/`, using the staged release's own service definitions (`rig-helper --probe`). Records which launchd jobs are loaded and the components `Ping` reports, and, with `--smoke-image`, runs a baseline smoke container on the current release. | nothing |
| `draining` | Verifies the staged bundle, payload and replacements again, and that this process is signed by Micropod's team. With `--drain` (or `--drain-timeout`, `--drain-socket`), asks Cuttlefish to drain (see [The drain](#the-drain)). | nothing |
| `stopping` | Freezes the app (SIGSTOP), so it neither respawns agents nor runs its quit path. Ends the agents it spawned from its bundle gracefully (SIGTERM, then SIGKILL after 10 s), so the API's in-process VMs, docker-shim and shared-fs tear down. Then SIGKILLs the app, and runs `launchctl bootout` for each retained service and for `dev.micropod.api`. The app never quits normally: its quit path is where Sparkle installs an update it staged for quit. | services stopped |
| `swapping` | `renamex_np(RENAME_SWAP)` exchanges the staged bundle with `/Applications/Micropod.app`. Records, launch agents, `connect/bin/MicropodAPI`, `micropod-guest` and `connect/VERSION` are each replaced atomically. An app that is neither release (replaced by something else since prepare) is never swapped. | app and files |
| `starting` | Bootstraps each job that was loaded. A job still loaded with another program is booted out and loaded again. Relaunches the app if it was running, and waits until it accepts on its control socket (see [Launching the app](#launching-the-app)). Activates the staged HVF payload when the machine is installed; with `--already-drained` (the default) or `--force-undrained` it restarts the machine even while containers run. | |
| `verifying` | Runs the health gate (see [Health gate](#health-gate)) within `--health-timeout` (120 s). | |
| `completing` | Keeps the swapped-out app as `releases/<previous>/`, releases the drain, garbage-collects. | |
| `completed` | Terminal. | |

`prepared` refuses when any of these hold:

- a Sparkle transaction, Sparkle's installer or runtime maintenance is in flight. An installer is Micropod's when Micropod's team signed it as Sparkle (`Autoupdate` or `org.sparkle-project.*`) and Sparkle tied it to Micropod: it runs from the app's Sparkle framework or from `~/Library/Caches/<app bundle identifier>/org.sparkle-project.Sparkle/`, or its arguments name the app's bundle identifier (`Autoupdate`) or path (`Updater.app`). Another app's Sparkle installer never counts, even one signed by the same team. A process whose signature cannot be read counts only by where it runs. The refusal names the process (pid and path);
- the installed app is not Micropod's signed app;
- this process is not signed by Micropod's team, which App Management requires of a process that replaces the app;
- either bundle is not a directory this account owns and can write, or the bundles are on different volumes;
- a file it would replace is a symbolic link;
- the release is already installed.

### Health gate

The gate judges the rig on what it ran before the upgrade. `prepared`
records which launchd jobs were loaded, which sockets accepted connections,
and every component `Ping` reported, with its state and release
(`baseline.observed` in the journal). The `verifying` phase passes only when
all of these hold:

- the sockets that accepted connections before the upgrade accept them again. A socket that is a link is checked through it: when `~/.micropod/docker.sock` links to the hvf engine's Docker socket, the engine's endpoint must answer;
- the Connect API answers `Ping` with `micropod_version` equal to the target, when it is one this upgrade replaced;
- each retained service (`docker-shim`, `shared-fs`) whose launchd job was loaded and that `Ping` reported `running` reports the target and `running`;
- `hvf-machine`, if `Ping` reported it `running`, reports `running` at the target when this upgrade installs the HVF payload, else at the release it ran before;
- the app reports the target version and revision;
- the smoke container runs and is removed, if it ran before the upgrade.

A service the rig does not run never fails the gate. When its job was not
loaded, it is not required. On an hvf rig the engine serves the Docker
endpoint itself, and the docker-shim job stays disabled. A service that
`Ping` did not report `running` before the upgrade is not required either.
The journal notes each service the gate does not require, and why. The
upgrade still moves such a service's record and launch agent to the new
release, so the job starts that release if it is loaded later. A record it
cannot move is left as it is, with a note. For a job that was loaded, that
refuses the upgrade.

A required service that does not come back fails the gate, and the upgrade
rolls back. The failure names the service, its state and release, its
launchd job and its log (`~/.micropod/services/<id>.log`), or for
`hvf-machine`, `micropod machine status`.

Only a rig upgrade moves a retained record. The desktop app writes a record
once, and `micropod setup` does not touch records. So a host installed
another way can run a retained service from an older payload than its app,
for example shared-fs from 0.13.0 under a 0.14.2 app. The next rig upgrade
moves the service to its target. The rollback gate expects each service at
the release `Ping` reported before the upgrade, not at the app's release.

## Resuming

Every step is idempotent by inspection, not by remembered progress:

- which bundle is installed is read from its Info.plist and its main executable's digest;
- a file is replaced only when its digest differs;
- a launchd job is booted out or in only when its loaded program differs from its plist.

A crash, a killed helper, a reboot or a re-login is resumed by running the
engine again:

- A resume in `draining` with an undrained outcome already recorded still refuses (unless `--force-undrained`). The refusal is written before the drain is released, so no crash can carry an undrained upgrade past the drain.
- A resume in `stopping` or `swapping` first checks that Sparkle's installer has not started meanwhile.
- A resume in `swapping` or `starting` stops everything again first. That ends whatever launchd reloaded at login and whatever app was opened since.
- A resume in `verifying` or `completing` starts everything again first.

The journal counts engine runs per phase, and the count resets when the phase
changes. A phase whose fifth run also crashes is abandoned the way a failed
step is: before anything changed the upgrade is refused, after a change it
rolls back.

## Rollback

A failure in `stopping` through `verifying` records `failure` and moves to
`rollingBack`. Rollback is best-effort step by step:

1. Stop the app and boot out each job.
2. Swap the previous bundle back if the target is installed.
3. Restore every saved file, or remove one that did not exist.
4. Bootstrap every job that was loaded and relaunch the app if it was running, whatever failed before.

With nothing left over it health-gates the restored release (the result is
noted, not required), releases the drain and ends `rolledBack` with the
reason. The restored release's gate requires the same components as the
forward gate. Each must be back at the release it ran before the upgrade.
`hvf-machine` must be back at its previous payload.

Otherwise it records what it could not restore:

- A failure that a retry might fix is retried by the next run, up to five runs in `rollingBack`.
- An app that is neither release, which no retry can fix, ends `recoveryRequired` at once. Services and the app are still started as they are.

`micropod update recover --rig` runs the rollback again.

## Abandoning and recovering

| Command | Phase | Effect |
| --- | --- | --- |
| `micropod update apply --abandon` | `prepared` or `draining` | Ends the upgrade as `refused` and releases its drain. Refused once services have stopped. |
| `micropod update recover --rig` | `prepared` or `draining` | Abandons the upgrade. |
| | `recoveryRequired` | Runs the rollback again. |
| | `stopping` through `completing`, or `rollingBack` | Resumes the upgrade. |
| | finished | Releases drains still outstanding. |

If the helper cannot be started, the prepared journal is refused, not left
waiting.

## Fencing

The rig upgrade never uses the Sparkle transaction store, and it never closes
desktop admission (`DesktopActivity`).

While a rig upgrade is under way, the app refuses to install a Sparkle update,
and Ping reports `KIND_UPGRADING`. An upgrade counts as under way in either
case:

- it is past `draining`;
- it is in `prepared` or `draining`, and an engine holds the lock or launchd has this operation's helper loaded (`launchctl print` names its binary).

A journal left in `prepared` by a CLI that died before starting its helper
fences nothing, and neither does a helper plist left behind.

The app leaves its retained services alone only while a live engine holds the
lock in a phase that replaces them.

## The launchd helper

`apply` prepares the journal in the foreground. It then copies `micropod-cli`
out of the staged bundle (or this CLI, when the staged one does not run
journal schema 1) into the operation directory and checks that the copy runs
(`update rig-helper --probe`). It then makes sure
`com.skunkworq.micropod.rig-upgrade` runs from `~/Library/LaunchAgents` with
`RunAtLoad` and `KeepAlive` on failure only:

- A launch lock serialises callers.
- A job already loaded from this helper is kickstarted, which starts it only if it is not running.
- A job left loaded by an earlier operation is replaced.

A launch that fails removes the plist again, so nothing loads it at the
next login.

The helper survives the app swap, a closed terminal or a preempted CI job,
restarts after a crash, and resumes at login after a reboot. It waits, bounded
(5 minutes), for a `--foreground` engine to finish.

Each helper is bound to its operation:

- It gets `--operation <uuid>` and refuses any other journal.
- Started for a `prepared` journal more than 10 minutes old, with no recent launch by a CLI, it abandons the journal instead of starting it: launchd loaded a leftover definition at login.

After 20 runs of one operation the helper gives up. The journal becomes:

- `refused`, before anything stopped;
- `completed`, if verified;
- `recoveryRequired` with the reason, otherwise, after the services and the app are started as they are.

When the journal is terminal or its budget is spent, the helper removes its
definition and boots itself out. `apply` follows the journal and exits 0 only
on `completed`. `--detach` returns after the handoff, and `--foreground` runs
the engine in the calling process instead.

### Launching the app

A relaunched app that shows up in the process table once may still exit, or
hang before it opens its control socket. Before, the launcher returned at
the first sight of the process. The health gate then failed with only `no
control socket at ~/.micropod/app-control.sock`, and with the app's
agents down, `~/micropod/share-cache/socket does not accept connections`.
Neither line said what the app did. The launcher now:

- waits up to 30 s for the app's single-instance lock (`~/Library/Application Support/micropod/app-instance.lock`) to be free. An app launched while the stopped one still holds it shows that one and exits at once. If the lock stays held, the launch fails, naming the PID and program that hold it;
- launches with `open -g -n`. `-n` starts an instance even while LaunchServices still counts the one just stopped. When the bundle declares `MicropodLaunchOutputUntilReady` in its Info.plist (releases from this one on), its stdout and stderr are appended to `~/.micropod/rig-upgrade/app.log`, with `MICROPOD_APP_OUTPUT=until-control-socket` in its environment. Once its control socket is up, the app points both at `/dev/null`, so the log holds what it wrote while starting and does not grow while it runs. The agents the app spawns (the Docker shim, the API server, shared-fs) write their own logs under `~/.micropod/run/`, with stdin from `/dev/null`, and are not given `MICROPOD_APP_OUTPUT`, so none of them writes to the launch log. An older bundle is launched without the log;
- waits up to 90 s for the app to accept on its control socket. An app that exits, or that is never seen running within 15 s, is launched once more;
- before it calls a launch failed, checks whether any instance of the bundle holds the single-instance lock and accepts on the control socket. A first launch slow to appear can take the lock while the second exits; the app is up, and the launch succeeds;
- records what happened, with times, in the journal's `appLaunch`, for example `2026-12-09T10:23:24Z 0.19.0: ~/Applications/Micropod.app exited 1.9 s after its launch; it wrote: micropod: another Micropod app is running for this user (pid 812); showing it instead; relaunched: opened its control socket 2.4 s after its launch`.

What the app wrote stays on the Mac: in the journal's `appLaunch`, which `micropod update status` shows (`rig.appLaunch` with `--json`, the `app launch:` line without). A launch that fails stops the upgrade there and rolls it back. The failure the journal records, and that `GetUpdateState` reports as the rollback reason, holds only what happened and when, in fixed words, for example `The app exited 1.9 s after its launch. Launched again, it was not seen running within 15.0 s of its launch. What it wrote is kept on the rig: micropod update status shows it.` It holds no output of the app, no path and no `; `.

#### How long a launch can take

One launch, all its waits together, is bounded by the upgrade's `--health-timeout` (120 s by default, at least 10 s), and the relaunch of the old app during a rollback by the same timeout, at most 60 s. Within that bound:

| What the app does | The launcher waits |
|---|---|
| opens its control socket | until it does |
| runs and never opens its control socket | 90 s, then fails (the health gate waited 120 s for it before) |
| exits at launch, twice | a few seconds each, then fails |
| is not seen running | 15 s, launches again, at most 15 s more, then fails |
| finds the single-instance lock held | up to 30 s, then fails |

The longest a failed upgrade keeps the app and engine out of service, counting only these waits, is 7 minutes: the launch (120 s) and the health gate (120 s) of the upgrade, then the relaunch of the old app (60 s) and the health gate of the rollback (120 s). The usual failure, an app that never opens its control socket, waits 90 s, and the rollback then waits only for the old app to come back. Before the launcher waited, the same waits came to 4 minutes (the two health gates), but the usual failure waited the whole 120 s of the first gate.

The app itself now says when its control socket cannot open. A Unix socket
listener that cannot bind its path waits for ever instead of failing, so the
app ran without the socket and said nothing. It now retries for as long as
it runs, 1 s after the first failure and doubling to at most 60 s between
attempts, and logs the first five failures and every tenth after. Each
failure is written to `~/.micropod/app-control.sock.failure.json` (since
when, how many attempts, the error, when it tries next), and removed once
the socket opens. `micropod status` shows it on its `app:` line
(`app.controlSocketFailure` with `--json`), and `micropod doctor` as the
`app-control-socket` check: neither can ask the app over the socket that
failed.

## UpdateState

The Connect API (Ping, GetSystem, GetUpdateState) and `micropod update
status` read the journal, so the state is visible while the app is down. All
of these are scope `desktop`:

- In flight: `KIND_UPGRADING`, with `phase` `rig-<phase>` (or `rig-rolling-back`), `operation_id`, `current_version` and `target_version`.
- `rolledBack`: `KIND_ROLLED_BACK`, with the reason.
- `refused`: `KIND_BLOCKED`.
- `recoveryRequired`: `KIND_RECOVERY_REQUIRED`.
- A staged release newer than the installed app: `KIND_STAGED`.

An upgrade in flight outranks every other state. Its outcome, or a staged
release, outranks a desktop that is merely current or unobservable.

A rig coordinator relays these reasons beyond the Mac and withholds a detail
that names a home directory or runs long. So the reason is reported on one
line, with the account's home directory written as `~`, and at most 480
bytes, cut with `…`.

## Retention

After a successful upgrade:

- **Release directories** keep the previous app and any newer staged release. When the previous app could not be moved, its only copy stays in the staged directory and is kept there.
- **Service payloads** keep the target, the payload the previous records named, anything a service record names, and anything a running process executes from.
- **Operation records** keep the current one and one previous.

Nothing in use is removed.

## The drain

The upgrade asks for a drain only with `--drain`, `--drain-timeout` or
`--drain-socket`. The drain is a `rig-upgrade` drain on Cuttlefish's maintenance socket
(`~/.cuttlefish/runner-state/micropod-maintenance.sock`), one JSON line each
way. The shapes are pinned in [contracts/rig-upgrade-drain.json](contracts/rig-upgrade-drain.json),
which both sides test against.

- **Request.** `{"action":"drain"|"abort"|"abortComplete","kind":"rig-upgrade","operation":"<uuid>"}`. No install root, runtime version or package digest is sent.
  - The operation and kind are pinned in the journal (`drainSpec`), and every drain, heartbeat and release names them.
  - The CLI or helper sending it is signed `com.skunkworq.micropod.cli`.
- **Reply.** `{"operation","phase","reason"}`:
  - `draining`: Cuttlefish holds new leases. Attempts still running after `min(CUTTLE_MAINTENANCE_GRACE, 60 s)` are preempted and handed back with `maintenance_preempted`, which keeps their retry budget.
  - `drained`.
  - `refused` or `blocked`, with a reason. Cuttlefish frames its refusals as `blocked`.
- **Unexpected answers.** A closed connection without a reply means an older Cuttlefish that rejects the unknown `kind`; so does an answer that is not one of these phases. Both are `incompatible`, never `draining`. A request that could not be written (no socket, unverified peer) is `unavailable`.
- **Polling.** Micropod polls every 2 s for up to `--drain-timeout` (120 s), measured from the first request and across resumes. When the time runs out while Cuttlefish is still `draining`, the rig is held and the upgrade goes ahead (`timedOut`).
- **Undrained rig.** With a coordinator configured, the upgrade is refused before anything stops when the outcome is any of these:
  - `refused`, at the deadline;
  - `incompatible`, at once;
  - `unavailable`, after 10 s.

  `--force-undrained` goes ahead anyway and says so loudly. A host with no coordinator configured skips the drain.
- **Heartbeat.** While services are down, the drain is re-sent every 20 s. This continues after `unavailable`, so a coordinator that comes back holds the rig. Cuttlefish releases the hold itself when no call arrives for two minutes.
- **Release.** `abort`, then `abortComplete`; the reply is `cancelled`. No local `fence.json` or host fence is involved.
  - `blocked` or `refused` with a reason containing "unknown" means Cuttlefish holds nothing.
  - An abort closed without a reply means "not held" only when Cuttlefish never acknowledged this drain. An older Cuttlefish rejects every call that way. Otherwise the close may be transient, and the release is retried.
  - Every drain is kept in `~/.micropod/rig-upgrade/unreleased-drains.json`, from before the first request until its release is confirmed, with whether Cuttlefish acknowledged it.
  - Any later engine run (including a new prepare that replaces the journal) and `recover --rig` release what is listed. Entries older than seven days are dropped.
- **Coordinators of other accounts.** Only this account's coordinator is asked to drain. A Cuttlefish maintenance socket found under another account's home is noted and logged, not used.

### What Cuttlefish implements

Cuttlefish's agent implements this side (skunkworq/cuttlefish `cmd/agent/micropod_rig_upgrade.go`, tested against the
same contract), including the bounded grace, preemption with `maintenance_preempted` and the release of a hold after
two minutes without a call. An agent older than that answers every rig-upgrade drain `incompatible`, and a configured
rig then refuses the upgrade unless `--force-undrained` is given. The contract asks of it:

- Accept a maintenance-socket peer signed `com.skunkworq.micropod.cli` (team `WFTX6CN23F`), as well as `com.skunkworq.micropod`, for `kind: rig-upgrade`.
- Decode the `kind` field (`micropodMaintenanceCall` decodes with `DisallowUnknownFields`).
- For this kind, skip the `validManagedRuntimeRoot` install-root check and the version, package digest, `localGeneration` and `targetState` validation. The request carries none of them.
- For this kind, take no host fence, and do not require the local admission `fence.json` to be absent on `abortComplete`.
- Answer every decoded rig-upgrade call with one reply line, never a silent close:
  - for `drain`: `draining`, `drained`, or `refused`/`blocked` with a reason;
  - for a release: `aborting` then `cancelled`;
  - for an operation it never recorded: `blocked` with a reason containing "unknown".

The list is repeated in the contract fixture as `cuttlefishMustImplement`.

A rig controller that triggers upgrades should run
`micropod update apply --disruptive --detach` (the helper outlives the job)
and watch `UpdateState` on Ping for `rig-*` phases and the terminal kind.
