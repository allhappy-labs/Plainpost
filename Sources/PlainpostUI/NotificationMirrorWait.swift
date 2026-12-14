import Foundation
import PlainpostCore

/// When a Sync Node push's open may stop looking for its message in the device's own mirror: the iPhone's
/// (`PlainpostAppRuntime.resolveNotificationOpen`, the only runtime with an in-app Node mirror). The Mac's Node alerts
/// come from its service after the mirror committed the message, so its open never waits on a pass.
///
/// The message can't be called gone before the device could know: until a mirror pass that could have brought it has
/// ended, the open keeps loading. With the push's account known at the tap, that is any pass since the mirror started;
/// with it unknown (a cold store still reading its Node accounts, or an account gone from this device), a pass that
/// started after the tap; and when the account turns up during the wait, a pass that started after that. Pass counts
/// are only taken from a live reading: a client that isn't running (stopped in the background, not started yet)
/// reads as unknown, and the count it reports once it runs again carries on from before its stop, so the baseline is
/// the first live reading. Then the base wait applies as before: past `softDeadline` only a pass already running then
/// is waited out. `cap` ends the wait whatever happens.
struct NotificationMirrorWait: Sendable {
    enum Decision: Equatable, Sendable {
        case keepLooking
        case stop
    }

    let softDeadline: ContinuousClock.Instant
    let cap: ContinuousClock.Instant
    /// The ended-pass count a pass that could have brought the message reaches; nil until a live reading.
    private(set) var conclusiveAt: Int?
    private let accountKnownAtTap: Bool
    private var accountKnown: Bool
    /// The account turned up while the passes couldn't be read: the next live reading sets the baseline after it.
    private var turnedUpUnread = false
    private var passRunningAtDeadline: Int?

    /// `accountKnown`: the device knows the Node account the push is for. `passes`: the mirror's passes at the tap
    /// (nil when they couldn't be read, or the client isn't running). `cap`: when the wait ends whatever happens
    /// (`capFactor` times the base wait from now unless given: an open looked for again on a new runtime keeps the
    /// first one's).
    init(
        now: ContinuousClock.Instant, wait: Duration, capFactor: Int = 12, cap: ContinuousClock.Instant? = nil,
        accountKnown: Bool, passes: DeviceNodeMirrorPasses?
    ) {
        softDeadline = now + wait
        self.cap = cap ?? now + wait * capFactor
        accountKnownAtTap = accountKnown
        self.accountKnown = accountKnown
        if let passes { conclusiveAt = Self.baseline(accountKnown: accountKnown, passes: passes) }
    }

    /// The count once a pass that starts from now has ended: a pass running now may have started before.
    private static func next(after passes: DeviceNodeMirrorPasses) -> Int { passes.finished + (passes.inFlight ? 2 : 1) }

    /// The account known: any pass since the mirror started covered it. Unknown: one that starts from now.
    private static func baseline(accountKnown: Bool, passes: DeviceNodeMirrorPasses) -> Int {
        accountKnown ? 1 : next(after: passes)
    }

    /// Whether a pass that could have brought the message has ended.
    func couldHaveArrived(_ passes: DeviceNodeMirrorPasses?) -> Bool {
        guard let conclusiveAt, let passes else { return false }
        return passes.finished >= conclusiveAt
    }

    /// Whether the open asks the mirror for another pass now: before the base deadline (a pass that failed backs
    /// off), and for as long as no pass could have brought the message.
    func asksForPasses(now: ContinuousClock.Instant, passes: DeviceNodeMirrorPasses?) -> Bool {
        now < softDeadline || !couldHaveArrived(passes)
    }

    mutating func decide(now: ContinuousClock.Instant, accountKnown known: Bool, passes: DeviceNodeMirrorPasses?) -> Decision {
        if now >= cap { return .stop }
        let turnedUp = known && !accountKnown
        accountKnown = accountKnown || known
        if let passes {
            if conclusiveAt == nil { conclusiveAt = Self.baseline(accountKnown: accountKnownAtTap, passes: passes) }
            // The account turned up (now, or while unread): only a pass that starts after it can have brought its mail.
            if turnedUp || turnedUpUnread {
                conclusiveAt = max(conclusiveAt ?? 0, Self.next(after: passes))
                turnedUpUnread = false
            }
        } else if turnedUp {
            turnedUpUnread = true
        }
        guard now >= softDeadline, couldHaveArrived(passes), let passes else { return .keepLooking }
        if let running = passRunningAtDeadline { return passes.finished > running ? .stop : .keepLooking }
        if passes.inFlight {
            passRunningAtDeadline = passes.finished
            return .keepLooking
        }
        return .stop
    }
}
