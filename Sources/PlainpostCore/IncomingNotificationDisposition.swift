import Foundation

/// The only notification decision an IMAP ingress is allowed to make while
/// committing a message.  A candidate without provider arrival evidence is
/// deliberately representable, but never raises an alert.
public enum IncomingNotificationDisposition: Equatable, Sendable {
    case ineligible
    case establishWatermark
    case candidate(providerArrivalAt: Date?)

    public var isEligible: Bool {
        guard case .candidate(let arrival) = self else { return false }
        return arrival != nil
    }

    public var providerArrivalAt: Date? {
        guard case .candidate(let arrival) = self else { return nil }
        return arrival
    }
}
