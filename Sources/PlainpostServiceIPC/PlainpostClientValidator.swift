import Foundation
import Security

public enum PlainpostClientCapability: String, CaseIterable, Equatable, Sendable {
    case app
    case cli
    case browserHost
    case agent
}

struct PlainpostAuditIdentity: Equatable, Sendable {
    let teamIdentifier: String
    let bundleIdentifier: String

    init(teamIdentifier: String, bundleIdentifier: String) {
        self.teamIdentifier = teamIdentifier
        self.bundleIdentifier = bundleIdentifier
    }
}

struct PlainpostAuditCodeVerifier: @unchecked Sendable {
    let copyGuestCode: @Sendable (Data) -> AnyObject?
    let createRequirement: @Sendable (String) -> AnyObject?
    let check: @Sendable (AnyObject, AnyObject) -> Bool

    init(
        copyGuestCode: @escaping @Sendable (Data) -> AnyObject?,
        createRequirement: @escaping @Sendable (String) -> AnyObject?,
        check: @escaping @Sendable (AnyObject, AnyObject) -> Bool
    ) {
        self.copyGuestCode = copyGuestCode
        self.createRequirement = createRequirement
        self.check = check
    }

    static let rejecting = Self(
        copyGuestCode: { _ in nil },
        createRequirement: { _ in nil },
        check: { _, _ in false }
    )

    #if os(macOS)
    static let live = Self(
        copyGuestCode: { auditToken in
            var guestCode: SecCode?
            let attributes = [
                kSecGuestAttributeAudit as String: auditToken
            ] as CFDictionary
            guard SecCodeCopyGuestWithAttributes(
                nil,
                attributes,
                SecCSFlags(),
                &guestCode
            ) == errSecSuccess, let guestCode else {
                return nil
            }
            return guestCode as AnyObject
        },
        createRequirement: { text in
            var requirement: SecRequirement?
            guard SecRequirementCreateWithString(
                text as CFString,
                SecCSFlags(),
                &requirement
            ) == errSecSuccess, let requirement else {
                return nil
            }
            return requirement as AnyObject
        },
        check: { code, requirement in
            guard CFGetTypeID(code) == SecCodeGetTypeID(),
                  CFGetTypeID(requirement) == SecRequirementGetTypeID() else {
                return false
            }
            return SecCodeCheckValidity(
                code as! SecCode,
                SecCSFlags(),
                (requirement as! SecRequirement)
            ) == errSecSuccess
        }
    )
    #else
    static let live = rejecting
    #endif
}

public final class PlainpostClientValidator: @unchecked Sendable {
    public static let teamIdentifier = "9XN7WN8JN2"

    private static let allowedIdentities: [(PlainpostClientCapability, String)] = [
        (.app, "com.marynavdovenko.Plainpost"),
        (.cli, "com.marynavdovenko.Plainpost.CLI"),
        (.browserHost, "com.marynavdovenko.Plainpost.BrowserHost"),
        (.agent, "com.marynavdovenko.Plainpost.BackgroundAgent"),
    ]

    private let verifier: PlainpostAuditCodeVerifier

    public init() {
        verifier = .live
    }

    init(verifier: PlainpostAuditCodeVerifier) {
        self.verifier = verifier
    }

    func capability(
        for identity: PlainpostAuditIdentity
    ) -> PlainpostClientCapability? {
        guard identity.teamIdentifier == Self.teamIdentifier else {
            return nil
        }
        return Self.allowedIdentities.first {
            $0.1 == identity.bundleIdentifier
        }?.0
    }

    public func capability(
        for connection: NSXPCConnection
    ) -> PlainpostClientCapability? {
        guard let auditToken = PlainpostXPCConnectionAuditTokenBridge
            .auditTokenData(for: connection) else {
            return nil
        }
        return capability(forAuditTokenData: auditToken)
    }

    /// The validated capability of the process at the other end of a connected Unix-domain socket, checked
    /// exactly as an XPC client is: its audit token (`LOCAL_PEERTOKEN`, taken by the kernel at connect) against
    /// the same designated requirements. The Local API's socket admits only `.browserHost` (issue #18). Nil when
    /// the token can't be read, and off macOS.
    public func capability(
        forUnixSocketDescriptor descriptor: Int32
    ) -> PlainpostClientCapability? {
        guard let auditToken = Self.peerAuditTokenData(forUnixSocketDescriptor: descriptor) else {
            return nil
        }
        return capability(forAuditTokenData: auditToken)
    }

    static func peerAuditTokenData(forUnixSocketDescriptor descriptor: Int32) -> Data? {
        #if os(macOS)
        var token = audit_token_t()
        var length = socklen_t(MemoryLayout<audit_token_t>.size)
        guard getsockopt(descriptor, SOL_LOCAL, LOCAL_PEERTOKEN, &token, &length) == 0,
              Int(length) == MemoryLayout<audit_token_t>.size else {
            return nil
        }
        return withUnsafeBytes(of: &token) { Data($0) }
        #else
        return nil
        #endif
    }

    func capability(
        forAuditTokenData auditToken: Data
    ) -> PlainpostClientCapability? {
        guard auditToken.count == MemoryLayout<audit_token_t>.size,
              let code = verifier.copyGuestCode(auditToken) else {
            return nil
        }

        var matches: [PlainpostClientCapability] = []
        for (capability, identifier) in Self.allowedIdentities {
            guard let requirement = verifier.createRequirement(
                Self.requirement(for: identifier)
            ) else {
                return nil
            }
            if verifier.check(code, requirement) {
                matches.append(capability)
            }
        }
        guard matches.count == 1 else {
            return nil
        }
        return matches[0]
    }

    /// Whether a validated caller may invoke a restricted service method.
    /// Only the app may use the Node session broker, read the Sync Node
    /// mail-mode status or start over after a lost vault key: every other
    /// client is refused before the request reaches the service.
    public static func permits(
        _ method: PlainpostServiceMethod,
        for capability: PlainpostClientCapability
    ) -> Bool {
        switch method {
        case .performNodeSessionRequest, .performNodeAccountCommand, .performNodeTrustCommand, .serviceIdentity, .startOverAfterVaultKeyLoss,
             .resetMailStorage, .resetMailStorageAnyway, .cancelCoreRequest:
            return capability == .app
        case .performCoreRequest:
            // The app's and the CLI's writes into the moved tables (P4-f2), and the native host's signed
            // PerformAction (the Local API grant), within each connection's admit-list.
            return capability == .app || capability == .cli || capability == .browserHost
        }
    }

    static func requirement(for identifier: String) -> String {
        "anchor apple generic and certificate leaf[subject.OU] = \"9XN7WN8JN2\" and identifier \"\(identifier)\""
    }
}
