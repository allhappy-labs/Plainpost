import Foundation
import PlainpostCore

/// What the menu bar shows about background state.
public struct PlainpostMenuBarStatus: Equatable, Sendable {
    public static let foreignServiceMessage =
        "Another Plainpost installation is running the background service."
    /// A locked vault stops everything, not only the alerts: say what the person is missing.
    public static let lockedMessage = "Plainpost is locked. Mail is not syncing."

    /// Most important first.
    public let messages: [String]
    public let offersUnlock: Bool
    public let offersLock: Bool
    /// The menu bar icon carries a lock: the menu's line is only seen by someone who opens it.
    public let showsLockedMark: Bool

    public init(
        vaultState: PlainpostVaultLaunchState,
        ownership: PlainpostServiceOwnership,
        lockError: String? = nil
    ) {
        var messages: [String] = []
        if let lockError { messages.append(lockError) }
        if case .foreign = ownership { messages.append(Self.foreignServiceMessage) }
        if vaultState == .locked { messages.append(Self.lockedMessage) }
        self.messages = messages
        offersUnlock = vaultState == .locked
        showsLockedMark = vaultState == .locked
        offersLock = vaultState == .ready
    }
}
