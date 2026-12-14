import Combine
import Foundation

/// What the Plainpost Sync step can do. `turnOn` is nil where this build doesn't offer hosted
/// Plainpost Sync; otherwise it presents the turn-on flow from onboarding.
public struct OnboardingSyncHooks {
    public let hasMembership: @MainActor () -> Bool
    public let turnOn: (@MainActor () -> Void)?
    public let useOwnServer: @MainActor () -> Void
    public let joinWithCode: @MainActor () -> Void

    public init(
        hasMembership: @escaping @MainActor () -> Bool,
        turnOn: (@MainActor () -> Void)?,
        useOwnServer: @escaping @MainActor () -> Void,
        joinWithCode: @escaping @MainActor () -> Void
    ) {
        self.hasMembership = hasMembership
        self.turnOn = turnOn
        self.useOwnServer = useOwnServer
        self.joinWithCode = joinWithCode
    }
}

extension OnboardingSyncHooks {
    /// Presents the turn-on flow from onboarding; nil where this build doesn't offer it
    /// (`PlainpostSyncAvailability.isTurnOnOffered()`, as the model's dependencies have it).
    @MainActor
    static func turnOnHook(sync: PlainpostSyncModel?) -> (@MainActor () -> Void)? {
        guard let sync, sync.dependencies.turnOnOffered else { return nil }
        return { sync.present(.onboarding) }
    }
}

/// The Plainpost Sync step: Turn on (when offered), Use my own server (Set Up / Join with a
/// Code) or Not now. A device that already syncs sees "Plainpost Sync is on." and Continue.
@MainActor
public final class OnboardingSyncModel: ObservableObject {
    /// The Use my own server sheet.
    @Published public var showsOwnServer = false

    private let hooks: OnboardingSyncHooks
    private let advance: @MainActor () -> Void
    /// A turn-on, set-up or join started from this page: only its membership moves on.
    private var startedHere = false
    /// Set up or Join, presented once the sheet has finished closing (macOS can't present a
    /// file picker or another sheet while one is still going away).
    private var pending: (@MainActor () -> Void)?

    public init(hooks: OnboardingSyncHooks, advance: @escaping @MainActor () -> Void) {
        self.hooks = hooks
        self.advance = advance
    }

    /// This device already syncs.
    public var isOn: Bool { hooks.hasMembership() }
    /// Turn on Plainpost Sync shows only where hosted Sync is offered, and not when on.
    public var offersTurnOn: Bool { hooks.turnOn != nil && !isOn }

    public func turnOn() {
        guard offersTurnOn, let turnOn = hooks.turnOn else { return }
        startedHere = true
        turnOn()
    }

    public func useOwnServer() { showsOwnServer = true }

    /// Set up from a server setup file: the sheet closes for the file picker.
    public func setUpOwnServer() {
        pending = hooks.useOwnServer
        showsOwnServer = false
    }

    public func joinWithCode() {
        pending = hooks.joinWithCode
        showsOwnServer = false
    }

    /// The device's membership changed.
    public func membershipChanged(isMember: Bool) {
        guard isMember, startedHere else { return }
        startedHere = false
        advance()
    }

    /// The Use my own server sheet finished closing: the chosen flow starts now.
    public func sheetDismissed() {
        guard let action = pending else { return }
        pending = nil
        startedHere = true
        action()
    }

    public func notNow() { advance() }
    public func continueOn() { advance() }
}
