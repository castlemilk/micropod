import XCTest

@testable import MicropodCore

final class ComposeServiceTests: XCTestCase {
    private func makeService() -> ComposeService {
        ComposeService(client: ContainerCLIClient())
    }

    func testParseSimpleComposeFile() async throws {
        let fixture = composeFixture(
            """
            services:
              web:
                image: nginx:1.27
                ports:
                  - "8080:80"
                environment:
                  - FOO=bar
              db:
                image: postgres:16
                environment:
                  POSTGRES_PASSWORD: secret
                volumes:
                  - pgdata:/var/lib/postgresql/data
                depends_on:
                  - web
            volumes:
              pgdata:
            """)
        let spec = try await makeService().parse(url: fixture)
        XCTAssertEqual(spec.services.count, 2)
        let web = spec.services.first { $0.name == "web" }
        XCTAssertEqual(web?.image, "nginx:1.27")
        XCTAssertEqual(web?.ports.count, 1)
        XCTAssertEqual(web?.ports[0].hostPort, 8080)
        XCTAssertEqual(web?.ports[0].containerPort, 80)
        XCTAssertEqual(web?.environment, ["FOO=bar"])

        let db = spec.services.first { $0.name == "db" }
        XCTAssertEqual(db?.environment, ["POSTGRES_PASSWORD=secret"])
        XCTAssertEqual(db?.dependsOn, ["web"])
        XCTAssertEqual(spec.volumes["pgdata"]?.name, "pgdata")
    }

    func testPlanOrdersDependencies() async throws {
        let fixture = composeFixture(
            """
            services:
              app:
                image: myapp:latest
                depends_on:
                  db:
                    condition: service_healthy
                  cache:
                    condition: service_started
              cache:
                image: redis:7
              db:
                image: postgres:16
                healthcheck:
                  test: ["CMD", "pg_isready", "-U", "postgres"]
            """)
        let spec = try await makeService().parse(url: fixture)
        let plan = try makeService().plan(spec: spec)

        let runIndexes = plan.steps.enumerated().compactMap { index, step -> (Int, String)? in
            if case .run(let request) = step {
                return (index, request.name ?? "")
            }
            return nil
        }
        let order = runIndexes.map(\.1)
        XCTAssertEqual(
            order, ["cache", "db", "app"],
            "dependent services must start after their dependencies (dict-form depends_on sorts keys)")

        let readinessIndexes = plan.steps.enumerated().compactMap { index, step -> (Int, String)? in
            if case .readiness(let service) = step { return (index, service.containerName) }
            return nil
        }
        XCTAssertEqual(readinessIndexes.map(\.1), ["db"], "readiness only for service_healthy dependencies")
    }

    func testPlanSkipsReadinessWithoutHealthyCondition() async throws {
        let fixture = composeFixture(
            """
            services:
              app:
                image: myapp:latest
                depends_on: [db]
              db:
                image: postgres:16
                healthcheck:
                  test: ["CMD", "pg_isready"]
            """)
        let spec = try await makeService().parse(url: fixture)
        let plan = try makeService().plan(spec: spec)
        let readinessSteps = plan.steps.filter {
            if case .readiness = $0 { return true }
            return false
        }
        XCTAssertTrue(readinessSteps.isEmpty, "plain depends_on must not probe health")
    }

    func testPlanBuildsFromContext() async throws {
        let fixture = composeFixture(
            """
            services:
              app:
                build:
                  context: .
                  dockerfile: Dockerfile.dev
            """)
        let spec = try await makeService().parse(url: fixture)
        let plan = try makeService().plan(spec: spec)
        let buildSteps = plan.steps.filter {
            if case .build = $0 { return true }
            return false
        }
        XCTAssertEqual(buildSteps.count, 1)
        if case .build(let request, let tag) = buildSteps[0] {
            XCTAssertTrue(
                request.contextDirectory.contains("compose-fixtures-"),
                "resolved context dir was \(request.contextDirectory)")
            XCTAssertEqual(request.dockerfile, "Dockerfile.dev")
            XCTAssertEqual(tag, "docker-compose-app:latest")
        } else {
            XCTFail("expected build step")
        }
    }

    func testPlanDetectsCycle() async throws {
        let fixture = composeFixture(
            """
            services:
              a:
                image: x
                depends_on: [b]
              b:
                image: y
                depends_on: [a]
            """)
        let spec = try await makeService().parse(url: fixture)
        XCTAssertThrowsError(try makeService().plan(spec: spec)) { error in
            XCTAssertTrue(error.localizedDescription.contains("cycle"))
        }
    }

    func testRunRequestFromCompose() async throws {
        let fixture = composeFixture(
            """
            services:
              web:
                image: nginx
                ports:
                  - "127.0.0.1:8080:80/udp"
                cpus: 0.5
                mem_limit: 256M
            """)
        let spec = try await makeService().parse(url: fixture)
        let plan = try makeService().plan(spec: spec)
        let runStep = plan.steps.first {
            if case .run = $0 { return true }
            return false
        }
        guard case .run(let request)? = runStep else {
            return XCTFail("expected run step")
        }
        XCTAssertEqual(request.cpus, 0.5)
        XCTAssertEqual(request.memory, "256M")
        XCTAssertEqual(request.publishedPorts.count, 1)
        XCTAssertEqual(request.publishedPorts[0].hostPort, 8080)
        XCTAssertEqual(request.publishedPorts[0].transportProtocol, "udp")
        XCTAssertTrue(request.labels.contains { $0.key == "com.skunkworq.micropod.compose" })
    }

    func testExternalNameOverridesAndHealthcheckDisable() async throws {
        let fixture = composeFixture(
            """
            services:
              app:
                image: nginx:1.27
                networks: [shared]
                volumes:
                  - extdata:/data
                healthcheck:
                  disable: true
            volumes:
              extdata:
                external:
                  name: shared-data-store
            networks:
              shared:
                external:
                  name: shared-net-42
            """)
        let spec = try await makeService().parse(url: fixture)

        let extData = spec.volumes["extdata"]
        XCTAssertTrue(extData?.external == true)
        XCTAssertEqual(extData?.externalName, "shared-data-store")

        let shared = spec.networks["shared"]
        XCTAssertTrue(shared?.external == true)
        XCTAssertEqual(shared?.externalName, "shared-net-42")

        let app = spec.services.first { $0.name == "app" }
        XCTAssertTrue(app?.healthcheckCommand.isEmpty == true, "disabled healthcheck must clear the probe")
        XCTAssertEqual(app?.healthcheckCommand, "")

        // External resources are not created by the plan.
        let plan = try makeService().plan(spec: spec)
        XCTAssertTrue(plan.createdNetworks.isEmpty)
        XCTAssertTrue(plan.createdVolumes.isEmpty)

        // The run request resolves external names and attaches networks.
        let runStep = plan.steps.first {
            if case .run = $0 { return true }
            return false
        }
        guard case .run(let request)? = runStep else {
            return XCTFail("expected run step")
        }
        XCTAssertEqual(request.networks, ["shared-net-42"])
        XCTAssertTrue(request.volumes.contains("extdata:/data"), "external volume mounts stay keyed")
    }

    func testBuildNoCacheParsed() async throws {
        let fixture = composeFixture(
            """
            services:
              app:
                build:
                  context: .
                  no_cache: true
            """)
        let spec = try await makeService().parse(url: fixture)
        XCTAssertTrue(spec.services[0].buildNoCache)
    }

    func testStopGracePeriodStampedOnRun() async throws {
        let fixture = composeFixture(
            """
            services:
              app:
                image: nginx:1.27
                stop_grace_period: 45s
            """)
        let spec = try await makeService().parse(url: fixture)
        XCTAssertEqual(spec.services[0].stopGracePeriodSeconds, 45)
        let plan = try makeService().plan(spec: spec)
        let runStep = plan.steps.first {
            if case .run = $0 { return true }
            return false
        }
        guard case .run(let request)? = runStep else {
            return XCTFail("expected run step")
        }
        XCTAssertTrue(
            request.labels.contains { $0.key == "com.skunkworq.micropod.stop-grace" && $0.value == "45" })
    }

    func testStartUpCancellationTerminatesProducerAndStreamPromptly() async throws {
        var service = Micropod_V1_ComposeServiceSpec()
        service.containerName = "slow-service"
        service.healthcheckCommand = "true"
        service.healthcheckStartPeriodSeconds = 30
        let plan = ComposePlan(steps: [.readiness(service)], composeName: "slow-stack")
        let execution = makeService().startUp(plan: plan)
        var iterator = execution.stream.makeAsyncIterator()
        let firstEvent = try await iterator.next()
        XCTAssertEqual(firstEvent, "Waiting for slow-service to be ready…")

        let clock = ContinuousClock()
        let cancelledAt = clock.now
        execution.task.cancel()
        await execution.task.value

        // Waiting out the start period instead would take 30 s.
        XCTAssertLessThan(cancelledAt.duration(to: clock.now), .seconds(10))
        do {
            _ = try await iterator.next()
            XCTFail("Expected the stream to finish with cancellation")
        } catch is CancellationError {
            // Expected.
        } catch {
            XCTFail("Expected CancellationError, got \(error)")
        }
    }

    func testStartUpCancellationDuringPullDoesNotReportSuccess() async throws {
        let executable = try executableFixture(
            """
            #!/bin/sh
            exec sleep 300
            """)
        defer { try? FileManager.default.removeItem(at: executable) }
        let service = ComposeService(client: ContainerCLIClient(executableURL: executable))
        let plan = ComposePlan(
            steps: [.pull(image: "slow:latest", force: true)],
            composeName: "slow-pull")
        let execution = service.startUp(plan: plan)
        var iterator = execution.stream.makeAsyncIterator()
        let firstEvent = try await iterator.next()
        XCTAssertEqual(firstEvent, "Pulling slow:latest…")

        execution.task.cancel()
        await execution.task.value

        do {
            let nextEvent = try await iterator.next()
            XCTFail("Expected cancellation, got \(nextEvent ?? "stream completion")")
        } catch is CancellationError {
            // Expected.
        } catch {
            XCTFail("Expected CancellationError, got \(error)")
        }
    }

    private func composeFixture(_ yaml: String) -> URL {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("compose-fixtures-\(UUID().uuidString)", isDirectory: true)
        try! FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let url = dir.appendingPathComponent("docker-compose.yml")
        try! yaml.write(to: url, atomically: true, encoding: .utf8)
        return url
    }

    private func executableFixture(_ contents: String) throws -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("compose-executable-\(UUID().uuidString)")
        try contents.write(to: url, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: url.path)
        return url
    }
}

// MARK: - 3.3 YAML round-trip

extension ComposeServiceTests {
    /// Serialize a parsed spec to YAML, re-parse it, and verify the round
    /// trip preserves the services/networks/volumes the parser understands.
    func testComposeYAMLRoundTrip() async throws {
        let fixture = composeFixture(
            """
            name: stack
            services:
              web:
                image: nginx:1.27
                ports:
                  - "8080:80"
                environment:
                  - FOO=bar
                networks:
                  - front
                healthcheck:
                  test: ["CMD", "true"]
                  interval: 2s
                  retries: 5
              db:
                image: postgres:16
                depends_on:
                  web:
                    condition: service_healthy
                volumes:
                  - pgdata:/var/lib/postgresql/data
            volumes:
              pgdata:
            networks:
              front:
            """)
        let spec = try await makeService().parse(url: fixture)
        let yaml = composeYAML(from: spec)
        XCTAssertTrue(yaml.contains("name: stack"), "missing name: \(yaml)")
        XCTAssertTrue(yaml.contains("image: nginx:1.27"))
        XCTAssertTrue(yaml.contains("8080:80"))
        XCTAssertTrue(yaml.contains("service_healthy"))

        // Re-parse the emitted YAML and compare the meaningful surface.
        let reparseURL = fixture.deletingLastPathComponent().appendingPathComponent("roundtrip.yml")
        try yaml.write(to: reparseURL, atomically: true, encoding: .utf8)
        let reparsed = try await makeService().parse(url: reparseURL)
        XCTAssertEqual(reparsed.name, spec.name)
        XCTAssertEqual(reparsed.services.count, spec.services.count)
        let web = reparsed.services.first { $0.name == "web" }
        XCTAssertEqual(web?.image, "nginx:1.27")
        XCTAssertEqual(web?.ports.map { "\($0.hostPort):\($0.containerPort)" }, ["8080:80"])
        XCTAssertEqual(web?.networks, ["front"])
        let db = reparsed.services.first { $0.name == "db" }
        XCTAssertEqual(db?.dependsOn, ["web"])
        XCTAssertEqual(db?.dependsOnConditions["web"], "service_healthy")
    }

    func testStartUpBatchesImageListAndRunsPullsInParallel() async throws {
        let logFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("compose-parallel-log-\(UUID().uuidString)")
        let gate = FileManager.default.temporaryDirectory
            .appendingPathComponent("compose-parallel-gate-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: gate, withIntermediateDirectories: true)
        defer {
            try? FileManager.default.removeItem(at: logFile)
            try? FileManager.default.removeItem(at: gate)
        }

        // Concurrency is proven by overlap, not by how long the pulls took:
        // each pull marks that it started, then finishes only once all three
        // have started. Pulls run one at a time never get past the first
        // one's wait, which gives up (and fails the pull) after 120 s.
        let executable = try executableFixture(
            """
            #!/bin/sh
            echo "$@" >> "\(logFile.path)"
            if [ "$1" = "image" ] && [ "$2" = "list" ]; then
                echo '[{"id":"img1","configuration":{"name":"present:1"},"variants":[]}]'
                exit 0
            fi
            if [ "$1" = "image" ] && [ "$2" = "pull" ]; then
                for image in "$@"; do :; done
                : > "\(gate.path)/$image"
                deadline=$(( $(date +%s) + 120 ))
                while [ "$(ls "\(gate.path)" | wc -l)" -lt 3 ]; do
                    if [ "$(date +%s)" -ge "$deadline" ]; then
                        echo "pull of $image never saw the other pulls start" >&2
                        exit 1
                    fi
                    sleep 0.05
                done
                echo "overlap $image" >> "\(logFile.path)"
                exit 0
            fi
            exit 0
            """)
        defer { try? FileManager.default.removeItem(at: executable) }

        let service = ComposeService(client: ContainerCLIClient(executableURL: executable))
        let plan = ComposePlan(
            steps: [
                .pull(image: "present:1", force: false),
                .pull(image: "missing:a", force: false),
                .pull(image: "missing:b", force: false),
                .pull(image: "missing:c", force: false),
            ],
            composeName: "parallel-stack")

        var events: [String] = []
        do {
            for try await event in service.up(plan: plan) {
                events.append(event)
            }
        } catch {
            return XCTFail("expected concurrent pulls, each waiting for the others to start: \(error)")
        }

        XCTAssertTrue(events.contains("Image present:1 already present"))
        XCTAssertTrue(events.contains("Pulled missing:a"))
        XCTAssertTrue(events.contains("Pulled missing:b"))
        XCTAssertTrue(events.contains("Pulled missing:c"))

        let log = try String(contentsOf: logFile, encoding: .utf8).split(separator: "\n")
        XCTAssertEqual(
            Set(log.filter { $0.hasPrefix("overlap ") }),
            ["overlap missing:a", "overlap missing:b", "overlap missing:c"],
            "every pull was still running when the last one started")
        let listCalls = log.filter { $0.contains("image list") }
        XCTAssertEqual(listCalls.count, 1, "expected one cached image list call across 4 pull steps, got \(listCalls)")
    }
}

// MARK: - env_file

extension ComposeServiceTests {
    /// A compose file in a fresh temp directory, with `files` beside it.
    private func envFileFixture(_ yaml: String, files: [String: String]) throws -> URL {
        let url = composeFixture(yaml)
        let dir = url.deletingLastPathComponent()
        for (name, contents) in files {
            try contents.write(to: dir.appendingPathComponent(name), atomically: true, encoding: .utf8)
        }
        return url
    }

    private func environment(_ yaml: String, files: [String: String], service: String = "web") async throws
        -> [String]
    {
        let spec = try await makeService().parse(url: try envFileFixture(yaml, files: files))
        return try XCTUnwrap(spec.services.first { $0.name == service }).environment
    }

    private func parseError(_ yaml: String, files: [String: String]) async throws -> String {
        let url = try envFileFixture(yaml, files: files)
        do {
            _ = try await makeService().parse(url: url)
        } catch {
            return error.localizedDescription
        }
        XCTFail("parse succeeded, expected an error")
        return ""
    }

    func testEnvFileShortFormString() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: app.env
            """, files: ["app.env": "A=1\nB=2\n"])
        XCTAssertEqual(env, ["A=1", "B=2"])
    }

    func testEnvFileShortFormList() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: [one.env, two.env]
            """, files: ["one.env": "A=1\n", "two.env": "B=2\n"])
        XCTAssertEqual(env, ["A=1", "B=2"])
    }

    func testEnvFileLongFormPathOnly() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file:
                  - path: app.env
            """, files: ["app.env": "A=1\n"])
        XCTAssertEqual(env, ["A=1"])
    }

    func testEnvFileNotRequiredMissingIsSkipped() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file:
                  - path: missing.env
                    required: false
                  - path: app.env
            """, files: ["app.env": "A=1\n"])
        XCTAssertEqual(env, ["A=1"])
    }

    func testEnvFileRequiredMissingNamesServiceAndPath() async throws {
        for envFile in ["missing.env", "[{path: missing.env, required: true}]", "[{path: missing.env}]"] {
            let message = try await parseError(
                """
                services:
                  web:
                    image: nginx
                    env_file: \(envFile)
                """, files: [:])
            XCTAssertTrue(message.contains("\"web\""), "names the service: \(message)")
            XCTAssertTrue(message.contains("/missing.env not found"), "names the path: \(message)")
        }
    }

    func testEnvFileRawFormatKeepsValuesVerbatim() async throws {
        setenv("MICROPOD_ENVFILE_RAW_HOST", "from-host", 1)
        defer { unsetenv("MICROPOD_ENVFILE_RAW_HOST") }
        let raw =
            #"QUOTED="a b""# + "\n"
            + "SINGLE='c d'\n"
            + "  # a comment\n"
            + "DOLLAR=$HOME/${USER}/$$\n"
            + #"BACKSLASH=a\nb\\c"# + "\n"
            + "INLINE=v # kept\n"
            + "TRAILING=x  \r\n"
            + "EMPTY=\n"
            + "MICROPOD_ENVFILE_RAW_HOST\n"
            + "MICROPOD_ENVFILE_RAW_UNSET\n"
            + "\n"
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file:
                  - path: raw.env
                    format: raw
            """, files: ["raw.env": raw])
        XCTAssertEqual(
            env,
            [
                #"QUOTED="a b""#, "SINGLE='c d'", "DOLLAR=$HOME/${USER}/$$", #"BACKSLASH=a\nb\\c"#,
                "INLINE=v # kept", "TRAILING=x  ", "EMPTY=", "MICROPOD_ENVFILE_RAW_HOST=from-host",
            ])
    }

    func testEnvFileDefaultFormatSyntax() async throws {
        setenv("MICROPOD_ENVFILE_HOST", "from-host", 1)
        defer { unsetenv("MICROPOD_ENVFILE_HOST") }
        let contents =
            "PLAIN=value\r\n"
            + "DOUBLE=\"a b\\tc\\n\\\"q\\\" \\$NOPE $$ ${MICROPOD_ENVFILE_HOST}\"\r\n"
            + "SINGLE='a b\\n $MICROPOD_ENVFILE_HOST'\r\n"
            + "export EXPORTED=yes\r\n"
            + "  YAML_STYLE: colon\r\n"
            + "UNQUOTED=$MICROPOD_ENVFILE_HOST-${PLAIN}\r\n"
            + "COMMENTED=value # comment\r\n"
            + "HASH=value#not-a-comment\r\n"
            + "QUOTED_COMMENT=\"x\" # comment\r\n"
            + "# a comment line\r\n"
            + "MICROPOD_ENVFILE_HOST\r\n"
            + "MICROPOD_ENVFILE_UNSET\r\n"
            + "EMPTY=\r\n"
            + "MULTI=\"line one\r\nline two\"\r\n"
            + "DEFAULTED=${MICROPOD_ENVFILE_UNSET:-fallback}\r\n"
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: app.env
            """, files: ["app.env": contents])
        XCTAssertEqual(
            env,
            [
                "PLAIN=value",
                "DOUBLE=a b\tc\n\"q\" $NOPE $ from-host",
                #"SINGLE=a b\n $MICROPOD_ENVFILE_HOST"#,
                "EXPORTED=yes",
                "YAML_STYLE=colon",
                "UNQUOTED=from-host-value",
                "COMMENTED=value",
                "HASH=value#not-a-comment",
                "QUOTED_COMMENT=x",
                "MICROPOD_ENVFILE_HOST=from-host",
                "EMPTY=",
                "MULTI=line one\r\nline two",
                "DEFAULTED=fallback",
            ])
    }

    func testLaterEnvFileOverridesEarlier() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: [first.env, second.env]
            """, files: ["first.env": "SHARED=first\nONLY_FIRST=1\n", "second.env": "SHARED=second\n"])
        XCTAssertEqual(env, ["SHARED=second", "ONLY_FIRST=1"])
    }

    func testEnvironmentMapOverridesEnvFileKeepingOtherKeys() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: app.env
                environment:
                  SHARED: compose-wins
                  EXTRA: added
            """, files: ["app.env": "FROM_FILE=file\nSHARED=file\n"])
        XCTAssertEqual(env, ["FROM_FILE=file", "SHARED=compose-wins", "EXTRA=added"])
    }

    func testEnvironmentListOverridesEnvFileKeepingOtherKeys() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: app.env
                environment:
                  - SHARED=compose-wins
                  - EXTRA=added
            """, files: ["app.env": "FROM_FILE=file\nSHARED=file\n"])
        XCTAssertEqual(env, ["FROM_FILE=file", "SHARED=compose-wins", "EXTRA=added"])
    }

    func testEnvFileMixedStringsAndMappings() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file:
                  - plain.env
                  - path: raw.env
                    format: raw
                  - path: optional.env
                    required: false
            """, files: ["plain.env": "A=\"quoted\"\n", "raw.env": "B=\"quoted\"\n"])
        XCTAssertEqual(env, ["A=quoted", #"B="quoted""#])
    }

    func testEnvFileUnknownFormatIsAnErrorNamingIt() async throws {
        let message = try await parseError(
            """
            services:
              web:
                image: nginx
                env_file:
                  - path: app.env
                    format: yaml
            """, files: ["app.env": "A=1\n"])
        XCTAssertTrue(message.contains("unsupported env_file format \"yaml\""), message)
        XCTAssertTrue(message.contains("\"web\""), message)
    }

    func testEnvFileValuesReachTheRunRequestAndRoundTrip() async throws {
        let url = try envFileFixture(
            """
            services:
              web:
                image: nginx
                env_file:
                  - path: raw.env
                    format: raw
                environment:
                  PRICE: $$5
            """, files: ["raw.env": "TEMPLATE=${NOT_INTERPOLATED} $HOME\n"])
        let spec = try await makeService().parse(url: url)
        let expected = ["TEMPLATE=${NOT_INTERPOLATED} $HOME", "PRICE=$5"]
        XCTAssertEqual(spec.services[0].environment, expected)

        // The resolved environment is what the service carries: the run
        // request gets it, and no env files for the runtime to read again.
        let plan = try makeService().plan(spec: spec)
        let runStep = plan.steps.first {
            if case .run = $0 { return true }
            return false
        }
        guard case .run(let request)? = runStep else { return XCTFail("expected run step") }
        XCTAssertEqual(request.env, expected)
        XCTAssertEqual(request.envFiles, [])

        // Serialized and parsed again, the literal `$`s stay literal.
        let reparseURL = url.deletingLastPathComponent().appendingPathComponent("roundtrip.yml")
        try composeYAML(from: spec).write(to: reparseURL, atomically: true, encoding: .utf8)
        let reparsed = try await makeService().parse(url: reparseURL)
        XCTAssertEqual(reparsed.services[0].environment, expected)
    }

    func testDotEnvUsesEnvFileSyntaxAndTheShellWins() async throws {
        setenv("MICROPOD_DOTENV_SHELL", "from-shell", 1)
        defer { unsetenv("MICROPOD_DOTENV_SHELL") }
        let spec = try await makeService().parse(
            url: try envFileFixture(
                """
                services:
                  web:
                    image: "nginx:${TAG}"
                    environment:
                      SHELL_VALUE: ${MICROPOD_DOTENV_SHELL}
                """,
                files: [".env": "TAG=\"1.27\" # pinned\nMICROPOD_DOTENV_SHELL=from-dotenv\n"]))
        XCTAssertEqual(spec.services[0].image, "nginx:1.27")
        XCTAssertEqual(spec.services[0].environment, ["SHELL_VALUE=from-shell"])
    }
}

// MARK: - env_file errors and warnings

extension ComposeServiceTests {
    /// A malformed env file fails with its path and line number, never with
    /// a value: env files hold secrets, and the error reaches CI logs.
    func testEnvFileErrorsCarryNoValues() async throws {
        let secret = "hunter2-s3cret"
        let cases: [(name: String, format: String, contents: String, want: String)] = [
            (
                "unexpected character", "", "OK=1\nBAD!KEY=\(secret)\n",
                "line 2: unexpected character \"!\" in a variable name"
            ),
            (
                "unterminated quote", "", "OK=1\nKEY=\"\(secret)\nMORE=\(secret)\n",
                "line 2: unterminated quoted value of KEY"
            ),
            ("raw without a name", "raw", "OK=1\n=\(secret)\n", "line 2: no variable name"),
            ("raw key with whitespace", "raw", "\(secret) \(secret)=x\n", "line 1: variable name contains whitespace"),
            ("raw line without =", "raw", "OK=1\n\n\(secret) \(secret)\n", "line 3: variable name contains whitespace"),
        ]
        for testCase in cases {
            let format = testCase.format.isEmpty ? "" : ", format: \(testCase.format)"
            let message = try await parseError(
                """
                services:
                  web:
                    image: nginx
                    env_file: [{path: app.env\(format)}]
                """, files: ["app.env": testCase.contents])
            XCTAssertFalse(
                message.contains("hunter2") || message.contains("s3cret"),
                "\(testCase.name): the error quotes the file's value: \(message)")
            XCTAssertTrue(message.contains(testCase.want), "\(testCase.name): \(message)")
            XCTAssertTrue(message.contains("/app.env"), "\(testCase.name): names the path: \(message)")
        }
    }

    /// In single quotes `\'` is an escaped quote and other backslashes stay:
    /// compose-go v2.17.0 and Compose's documentation (`VAR='Let\'s go!'` is
    /// `Let's go!`).
    func testSingleQuotedEscapedQuote() async throws {
        let env = try await environment(
            """
            services:
              web:
                image: nginx
                env_file: app.env
            """, files: ["app.env": #"QUOTE='it\'s'"# + "\n" + #"BACKSLASH='a\b\n'"# + "\n"])
        XCTAssertEqual(env, ["QUOTE=it's", #"BACKSLASH=a\b\n"#])
    }

    /// Exactly `env_file: [{path: x, required: false, format: raw}]`: read
    /// when the file is there, skipped when it is not.
    func testEnvFileOptionalRawExactForm() async throws {
        let yaml = """
            services:
              web:
                image: nginx
                env_file: [{path: x, required: false, format: raw}]
            """
        let present = try await environment(yaml, files: ["x": "RAW=\"kept\" $NOT\n"])
        XCTAssertEqual(present, [#"RAW="kept" $NOT"#])
        let absent = try await environment(yaml, files: [:])
        XCTAssertEqual(absent, [])
    }

    /// A plain `$VAR` or `${VAR}` nothing sets is docker compose's warning,
    /// once per name and naming the variable only; a default is not warned.
    func testUnsetVariablesAreWarnings() async throws {
        let url = try envFileFixture(
            """
            services:
              web:
                image: nginx:${MICROPOD_TEST_UNSET_TAG}
                env_file: app.env
                environment:
                  AGAIN: $MICROPOD_TEST_UNSET_TAG
                  DEFAULTED: ${MICROPOD_TEST_UNSET_DEFAULTED:-fallback}
            """,
            files: ["app.env": "FROM_FILE=\"$MICROPOD_TEST_UNSET_IN_FILE\"\nALT=${MICROPOD_TEST_UNSET_ALT:+x}\n"])
        let parsed = try await makeService().parseWithWarnings(url: url)
        XCTAssertEqual(
            parsed.warnings,
            [
                "The \"MICROPOD_TEST_UNSET_TAG\" variable is not set. Defaulting to a blank string.",
                "The \"MICROPOD_TEST_UNSET_IN_FILE\" variable is not set. Defaulting to a blank string.",
            ])
        XCTAssertEqual(parsed.spec.services[0].image, "nginx:")
    }

    /// For this release a `.env` the env-file syntax rejects is a warning
    /// (path and line number, no value) and is read line by line as before;
    /// an `env_file` entry with the same text is an error.
    func testMalformedDotEnvIsAWarningReadAsBefore() async throws {
        let dotEnv = "TAG=1.27\nBAD!KEY=hunter2-s3cret\nAFTER=\"yes\"\n"
        let url = try envFileFixture(
            """
            services:
              web:
                image: nginx:${TAG}
                environment:
                  AFTER: ${AFTER}
            """, files: [".env": dotEnv])
        let parsed = try await makeService().parseWithWarnings(url: url)
        XCTAssertEqual(parsed.spec.services[0].image, "nginx:1.27")
        XCTAssertEqual(parsed.spec.services[0].environment, [#"AFTER="yes""#], "read as before: quotes kept")
        XCTAssertEqual(parsed.warnings.count, 1, "\(parsed.warnings)")
        let warning = parsed.warnings.first ?? ""
        XCTAssertTrue(warning.contains("/.env: line 2: unexpected character \"!\" in a variable name"), warning)
        XCTAssertTrue(warning.contains("a later release"), warning)
        XCTAssertFalse(warning.contains("hunter2") || warning.contains("s3cret"), warning)

        let message = try await parseError(
            """
            services:
              web:
                image: nginx
                env_file: app.env
            """, files: ["app.env": dotEnv])
        XCTAssertTrue(message.contains("line 2: unexpected character"), message)
    }
}
