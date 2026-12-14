import Darwin
import Foundation
import PlainpostBrowserIntegration
import PlainpostLocalAPI
import PlainpostServiceIPC

#if os(macOS)
import AppKit
#endif

private let arguments = Array(CommandLine.arguments.dropFirst())

if arguments.first == "--install-hosts" {
    guard arguments.count == 3, arguments[1] == "--executable" else {
        exit(EX_USAGE)
    }
    do {
        let homeDirectory = ProcessInfo.processInfo.environment["HOME"]
            .map { URL(fileURLWithPath: $0, isDirectory: true) }
            ?? FileManager.default.homeDirectoryForCurrentUser
        try BrowserNativeHostInstaller().install(
            executableURL: URL(fileURLWithPath: arguments[2]),
            homeDirectory: homeDirectory
        )
        exit(EXIT_SUCCESS)
    } catch {
        exit(EXIT_FAILURE)
    }
}

let homeDirectory = ProcessInfo.processInfo.environment["HOME"]
    .map { URL(fileURLWithPath: $0, isDirectory: true) }
    ?? FileManager.default.homeDirectoryForCurrentUser
// The browser extension's grant (agent-actions design, section 16): the host's Secure Enclave key, beside Plainpost's
// database.
let grant = BrowserHostGrant.installed(homeDirectory: homeDirectory)

// `PlainpostBrowserBridge --pair`: the pairing code the person approves in Plainpost's Settings › Privacy › Connected
// Clients (the extension shows the same code when a request isn't approved yet). It runs before the caller check, so
// it never rotates the key (Local API review N6): any process of the person's can start the host, and a rotation
// would orphan the extension's approval. A new key is made only when the app answers that the approval ended.
if arguments.first == "--pair" {
    guard arguments.count == 1 else {
        FileHandle.standardError.write(Data(
            "Usage: PlainpostBrowserBridge --pair. A new key is made only when Plainpost says the extension's approval ended: revoke it in Settings › Privacy › Connected clients, then use the extension.\n".utf8))
        exit(EX_USAGE)
    }
    do {
        let code = try grant.pairingCode()
        print("Pairing code: \(code.text)")
        print("Key fingerprint: \(code.fingerprint)")
        print("Paste it in Plainpost: Settings › Privacy › Connected clients › Approve Client…")
        exit(EXIT_SUCCESS)
    } catch AgentClientKeyStoreError.noSecureEnclave {
        FileHandle.standardError.write(Data("This Mac has no Secure Enclave, so the extension's key can't be kept here.\n".utf8))
        exit(EXIT_FAILURE)
    } catch {
        FileHandle.standardError.write(Data("The extension's key couldn't be read or made.\n".utf8))
        exit(EXIT_FAILURE)
    }
}

guard BrowserCallerValidator.isAllowed(arguments: arguments) else {
    exit(EX_NOPERM)
}
let socketURL = homeDirectory.appendingPathComponent(
    "Library/Application Support/Plainpost/LocalAPI-v1.sock"
)
let client = LocalAPIUnixClient(socketURL: socketURL)
let serviceClient = PlainpostServiceClient(capability: .browserHost)
// Every frame signed under the grant; `mail.open`'s read state the signed PerformAction on the service's core channel.
let forwarder = BrowserHostForwarder(
    grant: grant,
    send: { request in
        try client.requestLaunchingApplicationIfNeeded(request, launchApplication: launchPlainpost)
    },
    channel: serviceClient
)

do {
    try BrowserBridgeRuntime.run(
        readFrame: {
            try NativeMessagingFrameCodec.readFrame(read: { count in
                try FileHandle.standardInput.read(upToCount: count) ?? Data()
            })
        },
        vaultIsUnlocked: {
            sharedVaultIsUnlocked(serviceClient)
        },
        lockedResponse: { request in
            BrowserBridgeResponse.unavailable(for: request)
        },
        forward: { request in
            guard BrowserBridgeResponse.isRequestAllowedForForwarding(request) else {
                return BrowserBridgeResponse.invalidRequest()
            }
            do {
                return try forwarder.forward(request)
            } catch {
                return BrowserBridgeResponse.unavailable(for: request)
            }
        },
        writeFrame: { response in
            try FileHandle.standardOutput.write(
                contentsOf: NativeMessagingFrameCodec.encode(response)
            )
        },
        onOutputFailure: {
            try? FileHandle.standardInput.close()
        }
    )
    exit(EXIT_SUCCESS)
} catch {
    exit(EX_DATAERR)
}

@Sendable private func sharedVaultIsUnlocked(
    _ client: PlainpostServiceClient
) -> Bool {
    let semaphore = DispatchSemaphore(value: 0)
    let result = LockedVaultStatus()
    Task {
        let unlocked = (try? await client.status().availability) == .unlocked
        result.set(unlocked)
        semaphore.signal()
    }
    guard semaphore.wait(timeout: .now() + .seconds(2)) == .success else {
        return false
    }
    return result.value
}

private final class LockedVaultStatus: @unchecked Sendable {
    private let lock = NSLock()
    private var unlocked = false

    var value: Bool {
        lock.withLock { unlocked }
    }

    func set(_ value: Bool) {
        lock.withLock {
            unlocked = value
        }
    }
}

@Sendable private func launchPlainpost() -> Bool {
    #if os(macOS)
    guard let applicationURL = NSWorkspace.shared.urlForApplication(
        withBundleIdentifier: "com.marynavdovenko.Plainpost"
    ) else {
        return false
    }
    let configuration = NSWorkspace.OpenConfiguration()
    configuration.activates = false
    configuration.addsToRecentItems = false
    NSWorkspace.shared.openApplication(
        at: applicationURL,
        configuration: configuration
    ) { _, _ in }
    return true
    #else
    return false
    #endif
}
