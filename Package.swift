// swift-tools-version: 6.2
import Foundation
import PackageDescription

// The CI service also runs this executable as a standalone launch agent.
let cliInfoPlist = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
    .appendingPathComponent("signing/micropod-cli-info.plist").path

let package = Package(
    name: "Micropod",
    platforms: [
        .macOS(.v26)
    ],
    products: [
        .library(name: "MicropodCore", targets: ["MicropodCore"]),
        // Public client SDK generated from proto/micropod/v1 — Connect-RPC
        // transport + retry/timeout/tracing interceptors. Sources live in
        // sdk/swift so the standalone package at sdk/swift/Package.swift
        // and this product share one implementation.
        .library(name: "MicropodSDK", targets: ["MicropodSDK"]),
        .executable(name: "MicropodApp", targets: ["MicropodApp"]),
        .executable(name: "MicropodRuntimeHost", targets: ["MicropodRuntimeHost"]),
        .executable(name: "MicropodRuntimeSetup", targets: ["MicropodRuntimeSetup"]),
        .executable(name: "MicropodMCP", targets: ["MicropodMCP"]),
        .executable(name: "MicropodBench", targets: ["MicropodBench"]),
        .executable(name: "MicropodAPI", targets: ["MicropodAPI"]),
        .executable(name: "micropod", targets: ["MicropodCLI"]),
        .executable(name: "micropod-docker-shim", targets: ["MicropodDockerShim"]),
        .executable(name: "micropod-sharedfs", targets: ["MicropodSharedFSDaemon"]),
    ],
    dependencies: [
        .package(url: "https://github.com/apple/swift-protobuf.git", from: "1.28.0"),
        .package(url: "https://github.com/jpsim/Yams.git", from: "5.1.0"),
        .package(url: "https://github.com/sparkle-project/Sparkle.git", from: "2.10.0"),
        // Native-runtime integration: the installed `container` 1.3.1 runtime
        // ships vminit 0.42.0; pin exactly so the generated SandboxContext
        // stubs match the guest agent on the wire.
        .package(url: "https://github.com/apple/containerization.git", exact: "0.42.0"),
        .package(url: "https://github.com/apple/swift-system.git", from: "1.4.0"),
        .package(url: "https://github.com/apple/swift-nio.git", from: "2.80.0"),
        // The API's HTTP/2 (h2c prior knowledge) and gRPC transport beside
        // its HTTP/1.1 server; already resolved for containerization's gRPC.
        .package(url: "https://github.com/apple/swift-nio-http2.git", from: "1.46.0"),
        // Sandbox egress proxy: TLS interception for injected secrets.
        .package(url: "https://github.com/apple/swift-nio-ssl.git", from: "2.37.0"),
        .package(url: "https://github.com/apple/swift-certificates.git", from: "1.21.0"),
        .package(url: "https://github.com/apple/swift-crypto.git", from: "3.15.0"),
    ],
    targets: [
        .target(name: "CPublishedTCP", publicHeadersPath: "include"),
        .target(
            name: "CPtyShim",
            publicHeadersPath: "include"
        ),
        .target(
            name: "MicropodCore",
            dependencies: [
                .product(name: "SwiftProtobuf", package: "swift-protobuf"),
                .product(name: "Yams", package: "Yams"),
                "CPtyShim",
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .executableTarget(
            name: "MicropodApp",
            dependencies: [
                "MicropodCore",
                "MicropodRuntime",
                "MicropodSharedFS",
                .product(name: "Sparkle", package: "Sparkle"),
            ],
            resources: [
                .copy("Resources/micropod-mark.png"),
                .copy("Resources/icons"),
                .copy("Resources/brandbrain"),
                .copy("Resources/uplift"),
                .process("Localizable.xcstrings"),
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .target(
            name: "MicropodRuntime",
            dependencies: [
                "CPtyShim",
                "CPublishedTCP",
                "MicropodCore",
                .product(name: "Containerization", package: "containerization"),
                .product(name: "ContainerizationEXT4", package: "containerization"),
                .product(name: "ContainerizationOS", package: "containerization"),
                .product(name: "ContainerizationOCI", package: "containerization"),
                .product(name: "ContainerizationExtras", package: "containerization"),
                .product(name: "SystemPackage", package: "swift-system"),
                .product(name: "NIOCore", package: "swift-nio"),
                .product(name: "NIOPosix", package: "swift-nio"),
                .product(name: "NIOSSL", package: "swift-nio-ssl"),
                .product(name: "X509", package: "swift-certificates"),
                .product(name: "Crypto", package: "swift-crypto"),
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .executableTarget(
            name: "MicropodMCP",
            dependencies: [
                "MicropodCore", "MicropodSharedFS", "MicropodBuildInfo",
                .product(name: "SwiftProtobuf", package: "swift-protobuf"),
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .executableTarget(
            name: "MicropodAPI",
            dependencies: [
                "MicropodCore", "MicropodRuntime", "MicropodBuildInfo",
                .product(name: "NIOCore", package: "swift-nio"),
                .product(name: "NIOPosix", package: "swift-nio"),
                .product(name: "NIOHTTP2", package: "swift-nio-http2"),
                .product(name: "NIOHPACK", package: "swift-nio-http2"),
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        // Nothing depends on it but the binaries that print a version, so
        // stamping it at release time recompiles one file.
        .target(name: "MicropodBuildInfo"),
        .target(name: "MicropodRuntimeHostKit", dependencies: ["MicropodCore", "MicropodRuntime"]),
        .executableTarget(
            name: "MicropodRuntimeHost", dependencies: ["MicropodRuntimeHostKit", "MicropodCore", "MicropodBuildInfo"]),
        .executableTarget(name: "MicropodRuntimeSetup", dependencies: ["MicropodCore"]),
        .testTarget(
            name: "MicropodAPITests",
            dependencies: [
                "MicropodAPI", "MicropodCore", .product(name: "SwiftProtobuf", package: "swift-protobuf"),
                .product(name: "NIOCore", package: "swift-nio"),
                .product(name: "NIOPosix", package: "swift-nio"),
                .product(name: "NIOHTTP2", package: "swift-nio-http2"),
                .product(name: "NIOHPACK", package: "swift-nio-http2"),
            ]),
        .testTarget(name: "MicropodRuntimeHostKitTests", dependencies: ["MicropodRuntimeHostKit", "MicropodCore"]),
        .executableTarget(
            name: "MicropodCLI",
            dependencies: [
                "MicropodCore", "MicropodSharedFS", "MicropodRuntime", "MicropodBuildInfo", "MicropodRuntimeHostKit",
                .product(name: "Crypto", package: "swift-crypto"),
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ],
            linkerSettings: [
                .unsafeFlags(
                    [
                        "-Xlinker", "-sectcreate", "-Xlinker", "__TEXT", "-Xlinker", "__info_plist",
                        "-Xlinker", cliInfoPlist,
                    ],
                    .when(platforms: [.macOS]))
            ]
        ),
        .executableTarget(
            name: "MicropodDockerShim",
            dependencies: ["MicropodCore", "MicropodSharedFS", "MicropodRuntime"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .executableTarget(
            name: "MicropodBench",
            dependencies: ["MicropodCore", "MicropodRuntime"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .target(
            name: "MicropodSDK",
            dependencies: [
                .product(name: "SwiftProtobuf", package: "swift-protobuf")
            ],
            path: "sdk/swift/Sources/MicropodSDK",
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .target(
            name: "MicropodSharedFS",
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .executableTarget(
            name: "MicropodSharedFSDaemon",
            dependencies: ["MicropodCore", "MicropodSharedFS"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodRuntimeTests",
            dependencies: ["MicropodRuntime", "MicropodCore"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodSharedFSTests",
            dependencies: ["MicropodSharedFS"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodCoreTests",
            dependencies: ["MicropodCore"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodCLITests",
            dependencies: ["MicropodCLI"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodAppTests",
            dependencies: ["MicropodApp", "MicropodCore", "MicropodRuntime"],
            // The rig panel's fixtures: live route answers, scrubbed.
            resources: [.copy("Fixtures")],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodIntegrationTests",
            dependencies: ["MicropodCore", "MicropodSharedFS"],
            exclude: ["Support", "Fixtures"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodDockerShimTests",
            dependencies: ["MicropodCore", "MicropodDockerShim", "MicropodRuntime", "MicropodSharedFS"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "MicropodMCPTests",
            dependencies: [
                "MicropodMCP", "MicropodCore", .product(name: "SwiftProtobuf", package: "swift-protobuf"),
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
