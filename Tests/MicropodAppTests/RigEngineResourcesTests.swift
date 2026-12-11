import Foundation
import MicropodCore
import XCTest

@testable import MicropodApp
@testable import MicropodRuntime

/// The machine's size as GetMachineResources answers it for the live rig:
/// 18 cores and 128 GiB, two 96 GiB disks; with `pending`, 12 vCPUs, 64 GiB
/// and a 128 GiB cache disk saved and waiting for a restart.
enum RigSizingFixture {
    static let gib: UInt64 = 1 << 30

    static func report(pending: Bool = true, failedOutcome: Bool = false) -> Micropod_V1_MachineResources {
        func resource(
            _ name: String, _ unit: String, current: UInt64?, configured: UInt64, used: Double?, min: UInt64,
            max: UInt64, step: UInt64, applies: String, bounds: String, allocated: UInt64? = nil
        ) -> Micropod_V1_MachineResource {
            .with {
                $0.name = name
                $0.unit = unit
                if let current { $0.current = current }
                $0.configured = configured
                if let current, configured != current, applies == "restart" { $0.pending = configured }
                if let used { $0.used = used }
                $0.min = min
                $0.max = max
                $0.step = step
                $0.applies = applies
                $0.bounds = bounds
                if let allocated { $0.hostAllocatedBytes = allocated }
            }
        }
        return .with {
            $0.resources = [
                resource(
                    "cpus", "vcpus", current: 16, configured: pending ? 12 : 16, used: 3.2, min: 1, max: 18, step: 1,
                    applies: "restart", bounds: "1 to 18: this Mac's 18 cores"),
                resource(
                    "memory", "bytes", current: 48 * gib, configured: (pending ? 64 : 48) * gib,
                    used: Double(21 * gib), min: 2 * gib, max: 96 * gib, step: gib, applies: "restart",
                    bounds: "2 GiB to 96 GiB: this Mac's 128 GiB less 32 GiB kept for macOS"),
                resource(
                    "os_disk", "bytes", current: 96 * gib, configured: 96 * gib, used: Double(70 * gib),
                    min: 96 * gib, max: 177 * gib, step: gib, applies: "restart",
                    bounds: "96 GiB (never shrunk) to 177 GiB", allocated: 94 * gib),
                resource(
                    "cache_disk", "bytes", current: 96 * gib, configured: (pending ? 128 : 96) * gib,
                    used: Double(23 * gib), min: 96 * gib, max: 145 * gib, step: gib, applies: "restart",
                    bounds: "96 GiB (never shrunk) to 145 GiB", allocated: 24 * gib),
                resource(
                    "cache_budget", "bytes", current: 28 * gib, configured: 28 * gib, used: Double(23 * gib),
                    min: gib, max: 96 * gib, step: gib, applies: "live", bounds: "1 GiB to 96 GiB: the cache disk"),
                resource(
                    "cache_max_age", "days", current: 30, configured: 30, used: nil, min: 1, max: 365, step: 1,
                    applies: "live", bounds: "1 to 365 days idle"),
                resource(
                    "cache_min_free", "bytes", current: 6 * gib, configured: 6 * gib, used: nil, min: gib,
                    max: 48 * gib, step: gib, applies: "live", bounds: "1 GiB to 48 GiB"),
            ]
            $0.phase = "running"
            $0.restartPending = pending
            $0.containersRunning = 5
            $0.host = .with {
                $0.cpus = 18
                $0.memoryBytes = 128 * gib
                $0.memoryReserveBytes = 32 * gib
                $0.volumeFreeBytes = 248 * gib
                $0.volumeReserveBytes = 93 * gib
                $0.disksUnwrittenBytes = 106 * gib
            }
            if failedOutcome {
                $0.lastOutcome =
                    "the first boot with 24 vCPU and 120 GiB failed (micropod-vmm exited with status 2), so the machine went back to 16 vCPU and 48 GiB. To try again: `micropod machine resize --cpus 24 --memory 122880m`"
                $0.lastOutcomeFailed = true
            }
        }
    }

    static func resource(_ name: String, in report: Micropod_V1_MachineResources) throws
        -> Micropod_V1_MachineResource
    {
        try XCTUnwrap(report.resources.first { $0.name == name })
    }
}

@MainActor
final class RigEngineResourcesTests: XCTestCase {
    private let gib = RigSizingFixture.gib

    private func controls(reader: FakeRigReader, client: FakeMachineControl, phase: String = "running")
        -> (RigControls, MachineModel, RigMonitor)
    {
        let monitor = RigMonitor(reader: reader)
        let machine = MachineModel(client: client)
        machine.applyForPreview(
            .with {
                $0.installed = true
                $0.readiness = phase
                $0.containersRunning = 2
            })
        let controls = RigControls(
            monitor: monitor, machine: machine, layout: HVFMachineLayout(root: URL(fileURLWithPath: "/tmp/no-rig")))
        return (controls, machine, monitor)
    }

    func testTheDraftSendsOnlyWhatMoved() throws {
        let report = RigSizingFixture.report(pending: false)
        var draft = RigResizeDraft()
        XCTAssertNil(draft.request(against: report))
        let cpus = try RigSizingFixture.resource("cpus", in: report)
        let budget = try RigSizingFixture.resource("cache_budget", in: report)
        draft.set(cpus, 12)
        draft.set(budget, 0)
        XCTAssertTrue(draft.moved(cpus))
        XCTAssertEqual(draft.value(cpus), 12)
        let request = try XCTUnwrap(draft.request(against: report))
        XCTAssertEqual(request.cpus, 12)
        XCTAssertTrue(request.hasCacheBudgetBytes)
        XCTAssertEqual(request.cacheBudgetBytes, 0, "no limit")
        XCTAssertFalse(request.hasMemoryBytes, "what was not moved is not sent")
        // Moved back to what the next start gets: no change.
        draft.set(cpus, 16)
        draft.set(budget, 28 * gib)
        XCTAssertTrue(draft.isEmpty)
        XCTAssertNil(draft.request(against: report))
    }

    func testSlidersSnapToStepsAndTheBudgetsLastStopIsNoLimit() throws {
        let report = RigSizingFixture.report(pending: false)
        let memory = RigSizingSlider(resource: try RigSizingFixture.resource("memory", in: report))
        XCTAssertEqual(memory.range, 2...96)
        XCTAssertEqual(memory.step, 1)
        XCTAssertEqual(memory.value(at: 64), 64 * gib)
        XCTAssertEqual(memory.value(at: 200), 96 * gib, "held to the bound")
        XCTAssertEqual(memory.position(48 * gib), 48)
        XCTAssertEqual([memory.lowerLabel, memory.upperLabel], ["2 GiB", "96 GiB"])
        let disk = RigSizingSlider(resource: try RigSizingFixture.resource("os_disk", in: report))
        XCTAssertEqual(disk.step, 4, "disks move 4 GiB at a time")
        XCTAssertEqual(disk.value(at: 50), 96 * gib, "never below the disk's size")
        XCTAssertEqual(disk.value(at: 101.3), 100 * gib, "snapped from the disk's size")
        XCTAssertEqual(disk.value(at: 176.8), 177 * gib, "the bound is a stop")
        let budget = RigSizingSlider(resource: try RigSizingFixture.resource("cache_budget", in: report))
        XCTAssertEqual(budget.range, 1...97, "one stop past the bound")
        XCTAssertEqual(budget.value(at: 97), 0, "the last stop is no limit")
        XCTAssertEqual(budget.position(0), 97)
        XCTAssertEqual(budget.upperLabel, "No limit")
        XCTAssertEqual(budget.value(at: 32.4), 32 * gib)
        var full = try RigSizingFixture.resource("cache_disk", in: report)
        full.max = full.min
        XCTAssertFalse(RigSizingSlider(resource: full).movable, "no room: the slider does not move")
        XCTAssertEqual(
            RigEngineResourcesSection.useLine(try RigSizingFixture.resource("cpus", in: RigSizingFixture.report())),
            "3.2 busy · runs 16 vCPU")
        XCTAssertEqual(
            RigEngineResourcesSection.useLine(try RigSizingFixture.resource("os_disk", in: report)),
            "70 GiB used · 94 GiB on the Mac")
    }

    func testSaveIsPreviewedByTheAPIAndSentOnlyOnceConfirmed() async throws {
        let reader = FakeRigReader()
        reader.sizingAnswer = RigSizingFixture.report(pending: false)
        reader.setResourcesAnswer = { request in
            .with {
                $0.changes = ["vCPUs 16 → 12 at the next restart", "cache budget 28 GiB → 32 GiB now"]
                $0.warnings = request.dryRun ? ["3.2 vCPUs are busy now"] : []
            }
        }
        let client = FakeMachineControl()
        let (controls, _, _) = controls(reader: reader, client: client)
        let request = Micropod_V1_SetMachineResourcesRequest.with {
            $0.cpus = 12
            $0.cacheBudgetBytes = 32 * gib
        }
        await controls.requestResize(request, restart: false)
        let plan = try XCTUnwrap(controls.resizePlan)
        XCTAssertEqual(
            reader.calls.filter { $0.hasPrefix("setResources") }, ["setResources dry"], "asking writes nothing")
        XCTAssertEqual(plan.title, "Save engine resources?")
        XCTAssertTrue(plan.waitsForRestart)
        XCTAssertTrue(plan.message.contains("• vCPUs 16 → 12 at the next restart"), plan.message)
        XCTAssertTrue(plan.message.contains("Note: 3.2 vCPUs are busy now"), plan.message)
        XCTAssertTrue(plan.message.contains("Nothing restarts now"), plan.message)
        controls.cancelResize()
        XCTAssertNil(controls.resizePlan)
        XCTAssertEqual(reader.setResourcesRequests.filter { !$0.dryRun }.count, 0, "cancel sends nothing")

        await controls.requestResize(request, restart: false)
        await controls.confirmResize(try XCTUnwrap(controls.resizePlan))
        let sent = try XCTUnwrap(reader.setResourcesRequests.last)
        XCTAssertFalse(sent.dryRun)
        XCTAssertFalse(sent.restart, "a save never restarts")
        XCTAssertEqual(sent.cpus, 12)
        XCTAssertTrue(controls.message?.hasPrefix("Saved: vCPUs 16 → 12") == true, controls.message ?? "")
        XCTAssertFalse(client.calls.contains { $0.hasPrefix("control") })
        XCTAssertEqual(reader.calls.last, "sizing", "the report is read again")
    }

    func testApplyAndRestartSavesThenRestartsNamingEveryContainer() async throws {
        let reader = FakeRigReader()
        reader.sizingAnswer = RigSizingFixture.report(pending: false)
        reader.containersAnswers = [.success([RigContainer(id: "a", name: "job-a")])]
        let client = FakeMachineControl()
        let (controls, _, _) = controls(reader: reader, client: client)
        await controls.requestResize(.with { $0.memoryBytes = 64 * gib }, restart: true)
        let plan = try XCTUnwrap(controls.machinePlan)
        XCTAssertNil(controls.resizePlan, "the restart's own confirmation asks")
        XCTAssertEqual(plan.action, .restart)
        XCTAssertEqual(plan.title, "Apply and restart the engine?")
        XCTAssertEqual(plan.confirmLabel, "Apply and stop 1 container")
        XCTAssertTrue(plan.message.contains("Saves, then restarts to apply:"), plan.message)
        XCTAssertTrue(plan.message.contains("• job-a"), plan.message)
        XCTAssertFalse(client.calls.contains { $0.hasPrefix("control") })
        await controls.confirmMachine(plan)
        XCTAssertEqual(reader.calls.filter { $0.hasPrefix("setResources") }, ["setResources dry", "setResources"])
        XCTAssertEqual(client.calls.filter { $0.hasPrefix("control") }, ["control restart force"])
        XCTAssertTrue(controls.message?.hasPrefix("Applied and restarted") == true, controls.message ?? "")
    }

    func testAChangeTheAPIRefusesRestartsNothing() async throws {
        let reader = FakeRigReader()
        reader.sizingAnswer = RigSizingFixture.report(pending: false)
        reader.setResourcesAnswer = { _ in
            throw LocalAPI.RemoteError(
                code: "invalid_argument", message: "the OS disk is 96 GiB; a disk is never shrunk (asked for 64 GiB)")
        }
        let client = FakeMachineControl()
        let (controls, _, _) = controls(reader: reader, client: client)
        await controls.requestResize(.with { $0.osDiskBytes = 64 * gib }, restart: true)
        XCTAssertNil(controls.machinePlan)
        XCTAssertTrue(controls.messageIsError)
        XCTAssertTrue(controls.message?.contains("never shrunk") == true, controls.message ?? "")
        XCTAssertFalse(client.calls.contains { $0.hasPrefix("control") })
    }

    func testARestartWithNothingMovedAppliesWhatWaitsAndOnlyThat() async throws {
        let reader = FakeRigReader()
        reader.containersAnswers = [.success([])]
        let client = FakeMachineControl()
        let (controls, _, monitor) = controls(reader: reader, client: client)
        reader.sizingAnswer = RigSizingFixture.report(pending: false)
        await monitor.read(.sizing)
        await controls.requestResize(nil, restart: true)
        XCTAssertNil(controls.machinePlan, "nothing waits: nothing to restart for")
        XCTAssertEqual(controls.message, "Nothing waits for a restart.")

        reader.sizingAnswer = RigSizingFixture.report(pending: true)
        await monitor.read(.sizing)
        await controls.requestResize(nil, restart: true)
        let plan = try XCTUnwrap(controls.machinePlan)
        XCTAssertNil(plan.resize?.request, "nothing new is saved")
        XCTAssertEqual(
            plan.resize?.changes,
            ["CPU cores 16 vCPU → 12 vCPU", "Memory 48 GiB → 64 GiB", "Cache disk 96 GiB → 128 GiB"])
        XCTAssertTrue(plan.message.contains("The restart applies what waits:"), plan.message)
        XCTAssertTrue(plan.message.contains("interrupts nothing"), plan.message)
        await controls.confirmMachine(plan)
        XCTAssertFalse(reader.calls.contains { $0.hasPrefix("setResources") })
        XCTAssertEqual(client.calls.filter { $0.hasPrefix("control") }, ["control restart"])
    }

    func testAResizeTheMachineDefersStaysSavedAndSaysSo() async throws {
        let reader = FakeRigReader()
        reader.sizingAnswer = RigSizingFixture.report(pending: false)
        reader.containersAnswers = [.failure(URLError(.timedOut))]
        let client = FakeMachineControl()
        client.controlError = { _, _ in
            LocalAPI.RemoteError(
                code: "failed_precondition", message: "deferred: 2 running container(s) on the machine")
        }
        let (controls, machine, _) = controls(reader: reader, client: client)
        await controls.requestResize(.with { $0.cpus = 12 }, restart: true)
        await controls.confirmMachine(try XCTUnwrap(controls.machinePlan))
        XCTAssertEqual(client.calls.filter { $0.hasPrefix("control") }, ["control restart"], "never forced")
        XCTAssertNil(machine.deferral)
        XCTAssertTrue(controls.message?.contains("The change is saved and waits") == true, controls.message ?? "")
    }

    func testSizingIsReadOnceHiddenAndWhileTheMachineIsDown() async throws {
        let reader = FakeRigReader()
        reader.reachable = false
        reader.sizingAnswer = RigSizingFixture.report()
        let monitor = RigMonitor(reader: reader)
        XCTAssertTrue(RigMonitor.Source.sizing.readOnceHidden)
        XCTAssertFalse(RigMonitor.Source.sizing.needsEngine)
        XCTAssertNil(RigMonitor.Source.sizing.cadence.hidden)
        _ = await monitor.pass()
        let deadline = ContinuousClock.now + .seconds(30)
        while monitor.sizing.value == nil, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertEqual(monitor.sizing.value, RigSizingFixture.report())
        _ = await monitor.pass()
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(reader.calls.filter { $0 == "sizing" }.count, 1, "hidden: read once, then waits to be shown")
        // A read that only confirms what is shown is equal: no redraw.
        let before = monitor.sizing
        await monitor.read(.sizing)
        XCTAssertEqual(monitor.sizing, before)
    }
}
