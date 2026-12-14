#if DEBUG
import PlainpostAccountRuntime
import PlainpostServiceIPC
import SwiftUI
import PlainpostCore

/// The Sync Node page of a device whose membership went missing with its accounts kept (Reconnect This iPhone /
/// This Mac), over a scripted runner: for simulator screenshots and UI acceptance (`PLAINPOST_SYNC_NODE_MISSING_PREVIEW`;
/// `address` opens the server-address prompt as Reconnect does when the stored session is gone too).
public struct SyncNodeMembershipMissingPreview: View {
    @StateObject private var page: NodeAccountPageModel
    private let opensAddressPrompt: Bool

    public init(opensAddressPrompt: Bool = false) {
        self.opensAddressPrompt = opensAddressPrompt
        _page = StateObject(wrappedValue: NodeAccountPageModel(dependencies: .init(
            performer: PreviewRunner(), authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Olha’s iPhone",
            profileStore: EmptyProfileStore(),
            localMembershipHint: { true }, securityAlert: { _ in })))
    }

    public var body: some View {
        NavigationStack {
            Form {
                NodeAccountPageContent(model: page)
            }
            .formStyle(.grouped)
            .navigationTitle(NodeWording.current.productName)
        }
        .nodeAccountPageFlows(page)
        .task {
            await page.refresh()
            if opensAddressPrompt { await page.reconnectThisDevice() }
        }
    }

    private struct EmptyProfileStore: SyncNodeBootstrapProfileStoring {
        func load() throws -> SyncNodeBootstrapProfile? { nil }
        func importProfile(_ profile: SyncNodeBootstrapProfile) throws {}
        func retire(expectedCapabilityID: Data) throws {}
    }

    /// Missing until Reconnect has an address; then a member.
    private actor PreviewRunner: PlainpostNodeTrustPerforming {
        private var state: PlainpostNodeAccountState = {
            var state = PlainpostNodeAccountState.none
            state.membershipMissing = true
            state.membershipMissingSince = Date(timeIntervalSince1970: 1_794_474_611)
            return state
        }()

        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            switch command {
            case .reconnect(nil, _, _):
                return PlainpostNodeTrustReply(state: state, failure: .reconnectNeedsAddress)
            case .reconnect:
                state = PlainpostNodeAccountState(membership: .member, hasSession: true, host: "node.example.ts.net")
                return PlainpostNodeTrustReply(state: state, outcome: .reconnected)
            default:
                return PlainpostNodeTrustReply(state: state)
            }
        }
    }
}
#endif
