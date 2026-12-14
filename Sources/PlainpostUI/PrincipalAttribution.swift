import Foundation
import PlainpostAccountProtocol

/// Who wrote a conversation object or a shared item, as both apps name them (#41 H9, crypto and operations hygiene
/// design, O5 A). A conversation object's `owner` and a shared item's writer are a principal: a person's trust v2 person
/// ID (lowercase UUID) or the team's (the tenant's account ID). When a person leaves, the Node keeps the team-visible
/// items they wrote under their stable principal ID; a principal that no record of the device's trust head carries
/// (a device, a recovery key) is a former member's. Every view that shows an author asks this one presenter, so the
/// iPhone and the Mac name the same principal the same way.
public enum PrincipalAttribution: Equatable, Sendable {
    /// The person viewing.
    case you
    /// Another person the trust head carries.
    case member
    /// The team (the tenant's account ID).
    case team
    /// A principal no record of the trust head carries.
    case formerMember

    public enum Copy {
        public static let you = "You"
        public static let member = "Member"
        public static let team = "Team"
        public static let formerMember = "Former member"
    }

    public var label: String {
        switch self {
        case .you: Copy.you
        case .member: Copy.member
        case .team: Copy.team
        case .formerMember: Copy.formerMember
        }
    }
}

public struct PrincipalAttributionPresenter: Equatable, Sendable {
    /// The person IDs any record of the head carries (a recovery key counts), or nil before the device holds a head.
    public let currentPersons: Set<String>?
    public let viewer: String?
    public let teamPrincipal: String?

    public init(currentPersons: Set<String>?, viewer: String? = nil, teamPrincipal: String? = nil) {
        self.currentPersons = currentPersons
        self.viewer = viewer
        self.teamPrincipal = teamPrincipal
    }

    /// From the device's verified trust head; `viewer` is this device's own record. The Node's record (the all-zero
    /// person) names nobody.
    public init(head: AccountTrustStateV2?, viewer: AccountDeviceID? = nil) {
        self.init(
            currentPersons: head.map { Set($0.members.filter { !$0.personID.isZero }.map(\.personID.rawValue)) },
            viewer: viewer.flatMap { head?.member($0) }.flatMap { $0.personID.isZero ? nil : $0.personID.rawValue },
            teamPrincipal: head?.accountID.rawValue
        )
    }

    public func attribution(of principal: String) -> PrincipalAttribution {
        if let teamPrincipal, principal == teamPrincipal { return .team }
        if let viewer, principal == viewer { return .you }
        // Without a head the device can't tell who left: it names nobody a former member.
        guard let currentPersons else { return .member }
        return currentPersons.contains(principal) ? .member : .formerMember
    }

    public func label(of principal: String) -> String { attribution(of: principal).label }
}
