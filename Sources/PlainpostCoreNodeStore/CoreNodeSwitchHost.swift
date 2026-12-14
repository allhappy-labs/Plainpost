import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostNodeMailMode
import PlainpostProtocolTypes

/// The Direct↔Node switch's one host request (phase 6 plan, decision 9; P6-sw): `NodeSwitchMoving`, whether a move
/// (or Sign In Again) is in flight, the host's own set: the core's passes leave switches alone meanwhile. Both apps
/// answer it the same way: the Mac service's, the iPhone app's. Since CR-5 the switcher reads the core's own account
/// registry (a sign-in here is the vault's `SecretProbe`, `CoreSecretHost`) and writes and removes its catalog
/// accounts itself, so `NodeSwitchAccounts`, `NodeSwitchAddAccount` and `NodeSwitchRemoveAccount` are gone.
/// `NodeSwitchMoving` stays until the move flow leaves Swift (CT-4).
public struct CoreNodeSwitchHost: Sendable {
    private let moving: @Sendable () async -> Bool

    /// - Parameter moving: whether a move is in flight: the Mac service's `ServiceNodeAccounts.moving` not empty,
    ///   the iPhone's attach in progress (or a switch blocked).
    public init(moving: @escaping @Sendable () async -> Bool) {
        self.moving = moving
    }

    /// The switch family in the host-request registry.
    public static let family = CoreHostRequests.Family(name: "nodeSwitch", unavailable: "no Node switch host is installed in this process") { request in
        if case .nodeSwitchMoving = request { return true }
        return false
    }

    /// Installs `host` as the process's switch answerer, or uninstalls it with nil.
    public static func install(_ host: CoreNodeSwitchHost?) {
        guard let host else { return CoreHostRequests.install(family, nil) }
        CoreHostRequests.install(family) { request in try await host.answer(request) }
    }

    /// The answer to one of the family's requests.
    public func answer(_ request: CoreAPIV1.HostRequest) async throws -> CoreAPIV1.HostResult {
        guard case .nodeSwitchMoving = request else {
            throw CoreHostRequests.Unavailable(description: "not a Node switch request")
        }
        return .nodeSwitchMovingResult(.init(moving: await moving()))
    }
}

/// The writer core as a move's switch half needs it (`NodeAccountMove.attach`), for both apps.
public enum CoreNodeAccountAttach {
    public static func core(_ core: PlainpostCore) -> NodeAccountMove.CoreAttach {
        NodeAccountMove.CoreAttach(
            submit: { request in try await core.submit(request) },
            errorCode: { error in
                if case let PlainpostCore.CoreError.failed(code, _) = error { return code }
                return nil
            })
    }
}
