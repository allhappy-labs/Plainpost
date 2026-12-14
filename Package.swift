// swift-tools-version: 6.2

import Foundation
import PackageDescription

// The Go mail core's xcframework (Spec A, A8), built by Scripts/build-core.sh into a git-ignored folder.
// Without it the manifest stops with "Run Scripts/build-core.sh", so a missing core fails loudly and never
// falls back. Stopping (rather than declaring a stub target) also keeps SwiftPM's manifest cache honest: it
// caches a manifest's evaluation by its text and environment, never the files it looked at, but it doesn't
// cache a failed evaluation, so the first evaluation after the xcframework appears is a fresh one, and every
// cached evaluation declares the same binary target. (Deleting Build/ after a build leaves that cached
// evaluation in place; SwiftPM then fails on the missing binary target's path.)
let coreXCFrameworkPath = "Build/PlainpostCore.xcframework"
guard FileManager.default.fileExists(
    atPath: URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent(coreXCFrameworkPath).path
) else {
    fatalError("Run Scripts/build-core.sh: \(coreXCFrameworkPath), the Go mail core, hasn't been built in this checkout")
}

let package = Package(
    name: "Plainpost",
    platforms: [
        .macOS(.v26),
        .iOS(.v26)
    ],
    products: [
        .library(name: "PlainpostCore", targets: ["PlainpostCore"]),
        .library(name: "PlainpostCoreBridge", targets: ["PlainpostCoreBridge"]),
        // The Mac app's writes to the service's writer core over XPC (P4-f2: CoreServiceClient).
        .library(name: "PlainpostCoreNodeStore", targets: ["PlainpostCoreNodeStore"]),
        .library(name: "PlainpostNodeSeeding", targets: ["PlainpostNodeSeeding"]),
        .library(name: "PlainpostLocalAPI", targets: ["PlainpostLocalAPI"]),
        .library(name: "PlainpostBrowserIntegration", targets: ["PlainpostBrowserIntegration"]),
        .library(name: "PlainpostLocalServer", targets: ["PlainpostLocalServer"]),
        .library(name: "PlainpostAI", targets: ["PlainpostAI"]),
        .library(name: "PlainpostDB", targets: ["PlainpostDB"]),
        .library(name: "PlainpostSecrets", targets: ["PlainpostSecrets"]),
        .library(name: "PlainpostServiceIPC", targets: ["PlainpostServiceIPC"]),
        .library(name: "PlainpostAccounts", targets: ["PlainpostAccounts"]),
        .library(name: "PlainpostCLI", targets: ["PlainpostCLI"]),
        .library(name: "PlainpostUI", targets: ["PlainpostUI"]),
        .library(name: "PlainpostIOSRuntime", type: .static, targets: ["PlainpostIOSRuntime"]),
        .library(name: "PlainpostOperations", targets: ["PlainpostOperations"]),
        .library(name: "PlainpostOperationRuntime", targets: ["PlainpostOperationRuntime"]),
        .library(name: "PlainpostAccountProtocol", targets: ["PlainpostAccountProtocol"]),
        .library(name: "PlainpostNotificationAvatar", targets: ["PlainpostNotificationAvatar"]),
        .library(name: "PlainpostAccountRuntime", targets: ["PlainpostAccountRuntime"]),
        .library(name: "PlainpostNodeTransport", targets: ["PlainpostNodeTransport"]),
        .library(name: "PlainpostNodeMailMode", targets: ["PlainpostNodeMailMode"]),
        .library(name: "PlainpostRootAuthorityCore", targets: ["PlainpostRootAuthorityCore"]),
        .library(name: "PlainpostTestSupport", targets: ["PlainpostTestSupport"]),
        .executable(name: "PlainpostApp", targets: ["PlainpostApp"]),
        .executable(name: "PlainpostDesignSnapshot", targets: ["PlainpostDesignSnapshot"]),
        .executable(name: "PlainpostService", targets: ["PlainpostService"]),
        .executable(name: "PlainpostBackgroundAgent", targets: ["PlainpostBackgroundAgent"]),
        .executable(name: "PlainpostBrowserBridge", targets: ["PlainpostBrowserBridge"]),
        .executable(name: "PlainpostSmartInboxBenchmark", targets: ["PlainpostSmartInboxBenchmark"]),
        .executable(name: "PlainpostSearchBenchmark", targets: ["PlainpostSearchBenchmark"]),
        .executable(name: "plainpost", targets: ["plainpost"]),
        .executable(name: "plainpost-root-authority", targets: ["PlainpostRootAuthority"])
    ],
    dependencies: [
        .package(url: "https://github.com/groue/GRDB.swift.git", exact: "7.11.1"),
        .package(path: "Packages/Parley"),
    ],
    targets: [
        .binaryTarget(name: "PlainpostCoreC", path: coreXCFrameworkPath),
        .target(name: "PlainpostComposeHash"),
        .target(name: "PlainpostMailClassifier"),
        // PlainpostProtocolTypes: the action catalogue the MCP registry's action tools are generated from (agent-actions
        // slice 7).
        .target(name: "PlainpostCore", dependencies: ["PlainpostComposeHash", "PlainpostAccountProtocol", "PlainpostMailClassifier", "PlainpostProtocolTypes"]),
        // The Swift side of the Go mail core's C ABI (Spec A, A2). Only executables, apps and test bundles
        // depend on it: no library the Notification Service Extension or PlainpostRootAuthority links may
        // (A8). SwiftPM binary targets can't declare linker flags, so the archive's needs are here.
        .target(
            name: "PlainpostCoreBridge",
            dependencies: ["PlainpostAccounts", "PlainpostCore", "PlainpostProtocolTypes", "PlainpostCoreC", "PlainpostSecrets"],
            linkerSettings: [
                .linkedLibrary("resolv"), .linkedLibrary("sqlite3"),
                .linkedFramework("CoreFoundation"), .linkedFramework("Security"),
            ]
        ),
        // P4-e2: Node mail mode's store writes through the core (CoreNodeMirrorStore). Like PlainpostCoreBridge,
        // only executables, apps and test bundles may depend on it (A8).
        .target(
            name: "PlainpostCoreNodeStore",
            // P6-a: the Node host ports (CoreNodeSessionHost) answer from the Node session's custody (PlainpostAccountRuntime).
            dependencies: [
                "PlainpostAccountProtocol", "PlainpostAccountRuntime", "PlainpostAccounts", "PlainpostCoreBridge", "PlainpostCore", "PlainpostDB",
                // P6-sw: the switch host requests and the core attach word their answers with Node mail mode's.
                "PlainpostNodeMailMode", "PlainpostNodeTransport", "PlainpostProtocolTypes", "PlainpostServiceIPC",
            ]
        ),
        .testTarget(
            name: "PlainpostCoreNodeStoreTests",
            dependencies: [
                "PlainpostNodeSeeding",
                "PlainpostCoreNodeStore", "PlainpostCoreBridge", "PlainpostCore", "PlainpostDB", "PlainpostOperations", "PlainpostSecrets",
                "PlainpostProtocolTypes", "PlainpostServiceIPC", "PlainpostTestSupport", "PlainpostCoreTestSupport",
                "PlainpostAccountProtocol", "PlainpostAccountRuntime", "PlainpostAccounts", "PlainpostNodeMailMode", "PlainpostNodeTransport",
                .product(name: "GRDB", package: "GRDB.swift"),
            ]
        ),
        .testTarget(
            name: "PlainpostCoreBridgeTests",
            // P7-b1: CoreCalendarServiceTests drive the calendar service (PlainpostAccountRuntime) over a real core.
            dependencies: [
                "PlainpostCoreBridge", "PlainpostAccounts", "PlainpostCore", "PlainpostProtocolTypes", "PlainpostSecrets", "PlainpostTestSupport",
                "PlainpostAccountRuntime", "PlainpostNodeTransport",
                // P7-t1: calendar-draft-v1 and calendar-time-v1 run through the core's CalendarRules.
                "PlainpostCalendarPresentation",
                // Agent-actions slice 5: CoreMailActionsTests drive PlainpostDB's action client over a real core.
                "PlainpostDB",
            ]
        ),
        .target(name: "PlainpostLocalAPI", dependencies: ["PlainpostCore"]),
        // The native host's side of the Local API grant: its key, its signed frames and its read state on open.
        .target(name: "PlainpostBrowserIntegration", dependencies: ["PlainpostLocalAPI", "PlainpostServiceIPC", "PlainpostProtocolTypes"]),
        .target(
            name: "PlainpostLocalServer",
            dependencies: [
                "PlainpostAI", "PlainpostAccounts", "PlainpostCore", "PlainpostDB",
                "PlainpostLocalAPI", "PlainpostOperations", "PlainpostOperationRuntime", "PlainpostSecrets",
                // The Local API's socket authenticates its peer as the XPC listener does (issue #18), and checks each
                // request's signature against the browser extension's grant (the Local API grant).
                "PlainpostServiceIPC", "PlainpostProtocolTypes",
            ]
        ),
        .target(
            name: "PlainpostAI",
            dependencies: ["PlainpostCore", "PlainpostSecrets"]
        ),
        .target(
            name: "PlainpostDB",
            // PlainpostProtocolTypes: the generated core-api-v1 types its read seam speaks (phase 5 plan, decision 5),
            // not the bridge, so A8 holds.
            dependencies: [
                "PlainpostCore",
                "PlainpostSecrets",
                "PlainpostOperations",
                "PlainpostProtocolTypes",
                .product(name: "GRDB", package: "GRDB.swift")
            ]
        ),
        .target(name: "PlainpostSecrets"),
        .target(
            name: "PlainpostXPCObjC",
            path: "Sources/PlainpostXPCObjC",
            publicHeadersPath: "include"
        ),
        .target(
            name: "PlainpostServiceIPC",
            dependencies: [
                "PlainpostCore",
                "PlainpostOperations",
                "PlainpostProtocolTypes",
                "PlainpostXPCObjC",
            ]
        ),
        .target(
            name: "PlainpostServiceRuntime",
            dependencies: [
                "PlainpostDB",
                "PlainpostOperations",
                "PlainpostSecrets",
                "PlainpostServiceIPC",
            ]
        ),
        .target(
            name: "PlainpostAccounts",
            dependencies: ["PlainpostCore", "PlainpostDB", "PlainpostProtocolTypes", "PlainpostSecrets"]
        ),
        .target(
            name: "PlainpostCLI",
            dependencies: ["PlainpostAccounts", "PlainpostCore", "PlainpostDB", "PlainpostProtocolTypes", "PlainpostServiceIPC"]
        ),
        // P7-t1: the core-backed CalendarRules speak the generated core-api-v1 types (no bridge: A8).
        .target(name: "PlainpostCalendarPresentation", dependencies: ["PlainpostCore", "PlainpostNodeTransport", "PlainpostProtocolTypes"]),
        .testTarget(name: "PlainpostCalendarPresentationTests", dependencies: ["PlainpostCalendarPresentation", "PlainpostCore", "PlainpostNodeTransport", "PlainpostTestSupport"]),
        .target(
            name: "PlainpostUI",
            dependencies: ["PlainpostCalendarPresentation", "PlainpostAI", "PlainpostAccounts", "PlainpostAccountRuntime", "PlainpostNotificationAvatar", "PlainpostBrowserIntegration", "PlainpostCore", "PlainpostDB", "PlainpostProtocolTypes", "PlainpostLocalServer", "PlainpostServiceIPC", "PlainpostOperations", "PlainpostOperationRuntime", "PlainpostAgent", .product(name: "Parley", package: "Parley")]
        ),
        .target(
            name: "PlainpostAgent",
            // PlainpostProtocolTypes: the action contract's catalogue and results, which Ask Mail's mail tools are
            // generated from and read (agent-actions slice 6).
            dependencies: ["PlainpostCore", "PlainpostAI", "PlainpostProtocolTypes", .product(name: "ParleyCore", package: "Parley")]
        ),
        .testTarget(name: "PlainpostAgentTests", dependencies: ["PlainpostAgent", "PlainpostAI", "PlainpostProtocolTypes"]),
        .target(
            name: "PlainpostIOSRuntime",
            // P4-f1: the iPhone's mail runs on its in-process writer core. Only the iPhone app links this
            // library, so it may depend on the bridge (A8).
            dependencies: ["PlainpostAccounts", "PlainpostCore", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostDB", "PlainpostNodeMailMode", "PlainpostProtocolTypes", "PlainpostLocalServer", "PlainpostOperations", "PlainpostOperationRuntime", "PlainpostSecrets", "PlainpostUI"]
        ),
        .target(
            name: "PlainpostOperations",
            dependencies: ["PlainpostCore"]
        ),
        .target(
            name: "PlainpostOperationRuntime",
            dependencies: ["PlainpostAI", "PlainpostAccounts", "PlainpostCore", "PlainpostDB", "PlainpostSecrets", "PlainpostOperations"]
        ),
        // Generated by Scripts/protocol-codegen/codegen.py from Protocol/ schemas; no dependencies (the NSE links it).
        .target(name: "PlainpostProtocolTypes"),
        .target(name: "PlainpostAccountProtocol", dependencies: ["PlainpostMailClassifier", "PlainpostProtocolTypes"]),
        // The sender's photo on new-mail notifications (both apps): the monogram, the avatar cache, the
        // communication-notification intent. The Notification Service Extension links it, so it uses only
        // system frameworks: no Contacts, no network, no other module.
        .target(name: "PlainpostNotificationAvatar"),
        .testTarget(name: "PlainpostNotificationAvatarTests", dependencies: ["PlainpostNotificationAvatar"]),
        .target(
            name: "PlainpostRootAuthorityCore",
            dependencies: ["PlainpostAccountProtocol"],
            path: "Tools/PlainpostRootAuthority/Core"
        ),
        .target(name: "PlainpostNodeTransport", dependencies: ["PlainpostAccountProtocol", "PlainpostProtocolTypes"]),
        .target(
            name: "PlainpostAccountRuntime",
            // P7-b1: CoreCalendarService speaks the generated core-api-v1 calendar types (PlainpostProtocolTypes), never
            // the bridge, so A8 holds: the host hands it the bridge's calls as a CoreCalendarTransport.
            dependencies: ["PlainpostAccountProtocol", "PlainpostAccounts", "PlainpostCore", "PlainpostNodeTransport", "PlainpostProtocolTypes"],
            resources: [
                .copy("Resources/bip39-english.txt"),
                .copy("Resources/central-bootstrap-manifest-v1.json"),
                .copy("Resources/production-root-descriptor.json"),
                .copy("Resources/production-root-set.json"),
            ]
        ),
        .target(
            name: "PlainpostNodeMailMode",
            dependencies: [
                "PlainpostAccountRuntime", "PlainpostAccounts", "PlainpostCore", "PlainpostDB",
                "PlainpostNodeTransport", "PlainpostOperationRuntime", "PlainpostOperations",
                // P6-sw: the core's AttachNodeAccount answer and the pending-switch import speak core-api-v1 types.
                "PlainpostProtocolTypes", "PlainpostSecrets", "PlainpostServiceIPC",
            ]
        ),
        // DEBUG only (P6-f): the Swift Node-mode store writers the Swift Node client used, kept to seed Node-backed
        // accounts and mirrored rows for tests (SwiftPM and the iPhone's app-hosted tests) and the Mac's seeded app
        // (`DebugSeededStore`). Empty in release; nothing in production calls it.
        .target(
            name: "PlainpostNodeSeeding",
            dependencies: [
                "PlainpostCore", "PlainpostCoreBridge", "PlainpostDB", "PlainpostOperations", "PlainpostProtocolTypes",
                .product(name: "GRDB", package: "GRDB.swift"),
            ]
        ),
        .target(
            name: "PlainpostTestSupport",
            dependencies: ["PlainpostCore"]
        ),
        .target(
            name: "PlainpostRuntimeTestSupport",
            dependencies: [
                "PlainpostAccounts", "PlainpostCore", "PlainpostDB",
                "PlainpostLocalServer", "PlainpostOperationRuntime",
                "PlainpostOperations", "PlainpostSecrets",
                "PlainpostServiceIPC", "PlainpostTestSupport", "PlainpostUI",
                // P6-f: the Node-mode seeding writers (a seeding store is the tests' default Node host writer).
                "PlainpostNodeSeeding",
                // CR-6: the registry stand-in speaks the core's registry requests.
                "PlainpostProtocolTypes",
            ],
            path: "Tests/PlainpostRuntimeTestSupport"
        ),
        // Under XCTest every test store reads the moved tables through a real reader core (phase 5 plan, decision 5):
        // PlainpostDB's DEBUG store init finds this target's `@objc(PlainpostCoreTestReaderBootstrap)` class and it
        // installs a reader core per test core directory. It links the bridge, so only test bundles depend on it
        // (A8); every test target that reads mail does.
        .target(
            name: "PlainpostCoreTestSupport",
            dependencies: [
                "PlainpostCore", "PlainpostCoreBridge", "PlainpostDB", "PlainpostProtocolTypes", "PlainpostTestSupport",
                "PlainpostCalendarPresentation",
                .product(name: "GRDB", package: "GRDB.swift"),
            ],
            path: "Tests/PlainpostCoreTestSupport"
        ),
        .target(
            name: "PlainpostAccountDeletionTestSupport",
            dependencies: ["PlainpostCore", "PlainpostDB", "PlainpostOperations", "PlainpostTestSupport"],
            path: "Tests/PlainpostAccountDeletionTestSupport"
        ),
        .executableTarget(
            name: "PlainpostApp",
            dependencies: ["PlainpostUI", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostAccountRuntime", "PlainpostDB", "PlainpostNodeTransport", "PlainpostServiceIPC", "PlainpostTestSupport", "PlainpostNodeSeeding"]
        ),
        .executableTarget(
            name: "PlainpostDesignSnapshot",
            dependencies: ["PlainpostUI"]
        ),
        .executableTarget(
            name: "PlainpostService",
            dependencies: [
                "PlainpostAI", "PlainpostAccounts", "PlainpostCore", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostDB", "PlainpostLocalServer",
                "PlainpostSecrets", "PlainpostServiceIPC", "PlainpostServiceRuntime",
                "PlainpostOperations", "PlainpostOperationRuntime",
                "PlainpostNodeMailMode", "PlainpostAccountRuntime", "PlainpostNodeTransport",
            ]),
        .executableTarget(
            name: "PlainpostBackgroundAgent",
            dependencies: ["PlainpostAI", "PlainpostCore", "PlainpostDB", "PlainpostOperationRuntime", "PlainpostOperations", "PlainpostServiceIPC"]
        ),
        .executableTarget(
            name: "PlainpostBrowserBridge",
            dependencies: ["PlainpostBrowserIntegration", "PlainpostLocalAPI", "PlainpostServiceIPC"]
        ),
        .executableTarget(
            name: "PlainpostSmartInboxBenchmark",
            dependencies: ["PlainpostCore", "PlainpostAI", "PlainpostDB", "PlainpostOperationRuntime", "PlainpostOperations"]
        ),
        .executableTarget(
            name: "PlainpostSearchBenchmark",
            dependencies: [
                "PlainpostCore", "PlainpostCoreBridge", "PlainpostDB", "PlainpostProtocolTypes", "PlainpostTestSupport",
                .product(name: "GRDB", package: "GRDB.swift"),
            ]
        ),
        // P6-f's Release gate: the legacy app DBs `StoreSplitLegacyDatabaseTests` exports, upgraded and split by a
        // release build (Tools/PlainpostReleaseGate/main.swift says how to run it).
        .executableTarget(
            name: "PlainpostReleaseGate",
            dependencies: ["PlainpostCore", "PlainpostDB", "PlainpostProtocolTypes", .product(name: "GRDB", package: "GRDB.swift")],
            path: "Tools/PlainpostReleaseGate"
        ),
        .executableTarget(
            name: "PlainpostLocalServerTestHelper",
            path: "Tests/PlainpostLocalServerTestHelper"
        ),
        .executableTarget(
            name: "plainpost",
            dependencies: ["PlainpostCLI", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostServiceIPC"]
        ),
        .executableTarget(
            name: "PlainpostRootAuthority",
            dependencies: ["PlainpostAccountProtocol", "PlainpostRootAuthorityCore"],
            path: "Tools/PlainpostRootAuthority/CLI"
        ),
        .testTarget(
            name: "PlainpostCoreTests",
            // The rule tests evaluate through the Go core, the evaluator the apps install.
            dependencies: ["PlainpostCore", "PlainpostCoreBridge", "PlainpostTestSupport"]
        ),
        .testTarget(
            name: "PlainpostAITests",
            dependencies: ["PlainpostAI", "PlainpostDB", "PlainpostTestSupport", "PlainpostCoreTestSupport"]
        ),
        .testTarget(
            name: "PlainpostDBTests",
            dependencies: [
                "PlainpostNodeSeeding",
                "PlainpostAccountDeletionTestSupport",
                "PlainpostAccounts",
                "PlainpostCoreTestSupport",
                "PlainpostDB",
                "PlainpostSecrets",
                "PlainpostTestSupport",
            ]
        ),
        .testTarget(
            name: "PlainpostSearchBenchmarkTests",
            dependencies: [
                "PlainpostCore", "PlainpostCoreBridge", "PlainpostDB", "PlainpostSearchBenchmark", "PlainpostTestSupport",
                .product(name: "GRDB", package: "GRDB.swift"),
            ]
        ),
        .testTarget(
            name: "PlainpostAccountsTests",
            dependencies: ["PlainpostAccounts", "PlainpostCore", "PlainpostCoreBridge", "PlainpostTestSupport"],
            resources: [.copy("Fixtures")]
        ),
        .testTarget(
            name: "PlainpostSecretsTests",
            dependencies: ["PlainpostSecrets", "PlainpostAccounts", "PlainpostCore"]
        ),
        .testTarget(
            name: "PlainpostUITests",
            // The design-snapshot executable is the Mac's; without it the target also builds and runs on
            // the iOS simulator (Scripts/test-shared-ios.sh).
            dependencies: ["PlainpostNodeSeeding", .target(name: "PlainpostDesignSnapshot", condition: .when(platforms: [.macOS])), "PlainpostCalendarPresentation", "PlainpostUI", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostAccountRuntime", "PlainpostIOSRuntime", "PlainpostAccounts", "PlainpostBrowserIntegration", "PlainpostCore", "PlainpostDB", "PlainpostLocalAPI", "PlainpostLocalServer", "PlainpostSecrets", "PlainpostServiceIPC", "PlainpostOperations", "PlainpostOperationRuntime", "PlainpostTestSupport", "PlainpostRuntimeTestSupport", "PlainpostNodeMailMode", "PlainpostAgent", "PlainpostCoreTestSupport"]
        ),
        .testTarget(
            name: "PlainpostCLITests",
            dependencies: [
                "PlainpostCLI",
                "PlainpostCore",
                "PlainpostCoreTestSupport",
                "PlainpostDB",
                "PlainpostOperations",
                "PlainpostProtocolTypes",
                "PlainpostServiceIPC",
                "PlainpostTestSupport",
                // The `plainpost` executable's core installs (its writer and reader hooks, P5-r0b).
                "plainpost",
            ]
        ),
        .testTarget(
            name: "PlainpostIntegrationTests",
            dependencies: ["PlainpostNodeSeeding", "PlainpostAccounts", "PlainpostCLI", "PlainpostCore", "PlainpostCoreBridge", "PlainpostDB", "PlainpostSecrets", "PlainpostService", "PlainpostServiceIPC", "PlainpostOperations", "PlainpostOperationRuntime", "PlainpostTestSupport", "PlainpostRuntimeTestSupport", "PlainpostUI", "PlainpostIOSRuntime", "PlainpostCoreTestSupport"]
        ),
        .testTarget(
            name: "PlainpostOperationsTests",
            dependencies: ["PlainpostNodeSeeding", "PlainpostAI", "PlainpostCoreBridge", "PlainpostAccounts", "PlainpostCore", "PlainpostDB", "PlainpostSecrets", "PlainpostOperations", "PlainpostOperationRuntime", "PlainpostTestSupport", "PlainpostCoreTestSupport"]
        ),
        .testTarget(name: "PlainpostAppTests", dependencies: ["PlainpostApp", "PlainpostCoreTestSupport"]),
        .testTarget(
            name: "PlainpostAccountProtocolTests",
            dependencies: ["PlainpostAccountProtocol", "PlainpostProtocolTypes", "PlainpostTestSupport"]
        ),
        .testTarget(name: "PlainpostProtocolTypesTests", dependencies: ["PlainpostProtocolTypes", "PlainpostTestSupport"]),
        .testTarget(
            name: "PlainpostRootAuthorityTests",
            dependencies: ["PlainpostAccountProtocol", "PlainpostRootAuthorityCore"],
            path: "Tools/PlainpostRootAuthority/Tests"
        ),
        .testTarget(
            name: "PlainpostNodeTransportTests",
            dependencies: ["PlainpostNodeTransport", "PlainpostAccountProtocol", "PlainpostProtocolTypes", "PlainpostTestSupport"]
        ),
        .testTarget(
            name: "PlainpostAccountRuntimeTests",
            dependencies: ["PlainpostNodeSeeding", "PlainpostAccountProtocol", "PlainpostAccountRuntime", "PlainpostAccounts", "PlainpostNodeMailMode", "PlainpostDB", "PlainpostCoreTestSupport",
                           "PlainpostTestSupport"]
        ),
        .testTarget(
            name: "PlainpostLocalAPITests",
            dependencies: [
                "PlainpostCore", "PlainpostCoreBridge", "PlainpostDB", "PlainpostLocalAPI", "PlainpostLocalServer",
                "PlainpostLocalServerTestHelper", "PlainpostOperations", "PlainpostServiceIPC", "PlainpostTestSupport",
                // The Local API grant end to end: the native host's forwarder against the app's gate.
                "PlainpostBrowserIntegration", "PlainpostProtocolTypes",
                "PlainpostCoreTestSupport",
                .product(name: "GRDB", package: "GRDB.swift"),
            ]
        ),
        .testTarget(
            name: "PlainpostBrowserBridgeTests",
            dependencies: ["PlainpostBrowserIntegration", "PlainpostLocalAPI", "PlainpostServiceIPC", "PlainpostProtocolTypes",
                           "PlainpostTestSupport"]
        ),
        .testTarget(
            name: "PlainpostServiceIPCTests",
            dependencies: [
                "PlainpostNodeSeeding",
                "PlainpostCore", "PlainpostDB", "PlainpostOperations", "PlainpostProtocolTypes", "PlainpostSecrets",
                "PlainpostServiceIPC", "PlainpostServiceRuntime", "PlainpostCoreTestSupport",
            ]
        ),
        .testTarget(
            name: "PlainpostServiceTests",
            dependencies: [
                "PlainpostNodeSeeding",
                "PlainpostAccountDeletionTestSupport",
                "PlainpostAccounts", "PlainpostAI", "PlainpostCore", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostDB",
                "PlainpostLocalServer", "PlainpostOperationRuntime", "PlainpostOperations",
                "PlainpostSecrets", "PlainpostService", "PlainpostServiceIPC", "PlainpostTestSupport",
                "PlainpostNodeMailMode", "PlainpostAccountRuntime", "PlainpostNodeTransport", "PlainpostCoreTestSupport",
            ]
        ),
        .testTarget(
            name: "PlainpostNodeMailModeTests",
            dependencies: [
                "PlainpostNodeSeeding",
                "PlainpostAccountRuntime", "PlainpostCoreBridge", "PlainpostCoreNodeStore", "PlainpostAccounts", "PlainpostCore",
                "PlainpostDB", "PlainpostNodeMailMode", "PlainpostNodeTransport", "PlainpostOperationRuntime",
                "PlainpostOperations", "PlainpostSecrets", "PlainpostServiceIPC", "PlainpostTestSupport",
                "PlainpostAccountProtocol", "PlainpostCoreTestSupport", "PlainpostProtocolTypes",
            ]
        ),
    ]
)

// A file sees a type's members only from modules it imports itself (SE-0444). Without this, every
// View extension of a transitive dependency leaks in: MarkdownView's heading-only
// `padding(_:_:for:)` (reached through Parley) won `.padding(.horizontal, a + b)` from SwiftUI's
// padding, so those views padded nothing. `PaddingResolutionTests` keeps it that way.
for target in package.targets where target.type != .binary {
    target.swiftSettings = (target.swiftSettings ?? []) + [.enableUpcomingFeature("MemberImportVisibility")]
}
