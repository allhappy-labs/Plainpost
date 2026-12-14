import Foundation
import PlainpostAccountProtocol

public enum NotificationEnvironment: String, Codable, Equatable, Sendable {
    case sandbox
    case production

    /// The APNs environment the app's provisioning profile grants. A development-signed
    /// build gets sandbox tokens even in the Release configuration, so the build
    /// configuration can't decide it; an App Store build has no embedded profile.
    public static func provisioned(embeddedProfile: Data?) -> NotificationEnvironment {
        guard let embeddedProfile,
              let start = embeddedProfile.range(of: Data("<?xml".utf8)),
              let end = embeddedProfile.range(of: Data("</plist>".utf8), in: start.lowerBound..<embeddedProfile.endIndex),
              let plist = try? PropertyListSerialization.propertyList(
                  from: embeddedProfile[start.lowerBound..<end.upperBound], format: nil
              ) as? [String: Any],
              let entitlements = plist["Entitlements"] as? [String: Any],
              entitlements["aps-environment"] as? String == "development"
        else { return .production }
        return .sandbox
    }

    /// `provisioned(embeddedProfile:)` for the running app.
    public static var currentApp: NotificationEnvironment {
        provisioned(embeddedProfile: Bundle.main.url(forResource: "embedded", withExtension: "mobileprovision")
            .flatMap { try? Data(contentsOf: $0) })
    }
}

public protocol NotificationRegistrationStoring: Sendable {
    func load(_ key: NotificationRegistrationStoreKey) throws -> Data?
    func save(_ value: Data, for key: NotificationRegistrationStoreKey) throws
    func delete(_ key: NotificationRegistrationStoreKey) throws
}

public enum NotificationRegistrationStoreKey: String, Hashable, Sendable {
    /// The notification agreement key the Node seals this device's envelopes to.
    case agreementPrivateKey
    case previewPolicy
    /// Batch 7: the one context of a Node-account iPhone, good for every mailbox of its
    /// Sync Node (the notification extension reads it).
    case nodeAccountContext
}

public final class InMemoryNotificationRegistrationStore: NotificationRegistrationStoring, @unchecked Sendable {
    private let lock = NSLock()
    private var values: [NotificationRegistrationStoreKey: Data] = [:]
    public init() {}
    public func load(_ key: NotificationRegistrationStoreKey) throws -> Data? { lock.lock(); defer { lock.unlock() }; return values[key] }
    public func save(_ value: Data, for key: NotificationRegistrationStoreKey) throws { lock.lock(); values[key] = value; lock.unlock() }
    public func delete(_ key: NotificationRegistrationStoreKey) throws { lock.lock(); values.removeValue(forKey: key); lock.unlock() }
}

#if canImport(Security)
import Security

/// Device-only Keychain storage for the notification agreement key and the Node
/// account's notification context. Pass the application/extension access group configured
/// by the iOS target when one is available; omitting it uses the app's own
/// Keychain group and remains safe for builds without an extension.
public final class NotificationKeychainStore: NotificationRegistrationStoring, @unchecked Sendable {
    private let service: String
    private let accessGroup: String?

    public init(service: String = "com.marynavdovenko.Plainpost.notifications", accessGroup: String? = nil) {
        self.service = service
        self.accessGroup = accessGroup
    }

    public func load(_ key: NotificationRegistrationStoreKey) throws -> Data? {
        let query = baseQuery(key)
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query.merging([kSecReturnData as String: true], uniquingKeysWith: { $1 }) as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else { throw AccountRuntimeError.secretUnavailable }
        return data
    }

    public func save(_ value: Data, for key: NotificationRegistrationStoreKey) throws {
        guard !value.isEmpty else { throw AccountRuntimeError.corruptSecret }
        let query = baseQuery(key)
        let attributes: [String: Any] = [
            kSecValueData as String: value,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
            kSecAttrSynchronizable as String: false,
        ]
        let updateStatus = SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
        if updateStatus == errSecSuccess { return }
        guard updateStatus == errSecItemNotFound else { throw AccountRuntimeError.secretUnavailable }
        var add = query
        add.merge(attributes) { _, replacement in replacement }
        guard SecItemAdd(add as CFDictionary, nil) == errSecSuccess else { throw AccountRuntimeError.secretUnavailable }
    }

    public func delete(_ key: NotificationRegistrationStoreKey) throws {
        let status = SecItemDelete(baseQuery(key) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw AccountRuntimeError.secretUnavailable }
    }

    private func baseQuery(_ key: NotificationRegistrationStoreKey) -> [String: Any] {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: key.rawValue,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
        if let accessGroup { query[kSecAttrAccessGroup as String] = accessGroup }
        return query
    }
}
#endif

#if canImport(UIKit)
import UIKit

/// The app delegate forwards didRegister/didFail callbacks to this object.
/// Token bytes stay in memory until the coordinator submits them and are
/// never persisted or included in diagnostics.
@MainActor
public final class APNsTokenProvider: NSObject, @unchecked Sendable {
    private let application: UIApplication
    private var waiting: CheckedContinuation<Data, Error>?
    private var currentToken: Data?

    public init(application: UIApplication = .shared) { self.application = application }

    public func token() async throws -> Data {
        try Task.checkCancellation()
        if let currentToken { return currentToken }
        return try await withTaskCancellationHandler(operation: {
            try await withCheckedThrowingContinuation { continuation in
                guard !Task.isCancelled else {
                    continuation.resume(throwing: CancellationError())
                    return
                }
                waiting?.resume(throwing: CancellationError())
                waiting = continuation
                application.registerForRemoteNotifications()
            }
        }, onCancel: {
            Task { @MainActor [weak self] in self?.cancelWaitingRequest() }
        })
    }

    private func cancelWaitingRequest() {
        waiting?.resume(throwing: CancellationError())
        waiting = nil
    }

    public func resetCachedToken() {
        currentToken = nil
        cancelWaitingRequest()
    }

    @discardableResult
    public func didRegister(deviceToken: Data) -> Bool {
        guard !deviceToken.isEmpty else { waiting?.resume(throwing: AccountRuntimeError.untrustedResponse); waiting = nil; return false }
        let changed = currentToken != deviceToken
        currentToken = deviceToken
        waiting?.resume(returning: deviceToken); waiting = nil
        return changed
    }

    public func didFail(error: Error) {
        waiting?.resume(throwing: error); waiting = nil
    }
}
#endif
