import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostLocalAPI
import PlainpostOperations

public enum PlainpostLocalServerFactory {
    public static func make(
        socketURL: URL,
        store: SQLiteMailStore,
        lastSync: @escaping @Sendable () -> Date?,
        messageReading: MessageOpeningService,
        inboxSyncer: any PlainpostOperationClientProtocol,
        aiClient: any PlainpostOperationClientProtocol,
        selectedProviderID: @escaping @Sendable () -> String,
        deliveryService: any BrowserReplyDelivering,
        grants: @escaping LocalAPIGrantGate.Grants,
        peerPolicy: LocalAPIPeerPolicy = .signedBrowserHost
    ) throws -> LocalAPIUnixServer {
        // Every request is checked against the browser extension's grant before its route (agent-actions design,
        // section 16). `mail.open` only reads: the native host sends its read state as a signed PerformAction.
        let router = LocalAPIRouter(routes: [
            SessionStatusRoute(),
            UnreadListRoute(store: store, lastSync: lastSync),
            OpenMessageRoute(opening: messageReading),
            IncrementalSyncAllRoute(accountIDs: { store.accounts.map(\.id) }, syncer: inboxSyncer),
            AISummarizeRoute(store: store, aiClient: aiClient, selectedProviderID: selectedProviderID),
            ReplyBeginRoute(store: store),
            DraftReadRoute(store: store),
            DraftUpdateRoute(store: store),
            AIDraftReplyRoute(store: store, aiClient: aiClient, selectedProviderID: selectedProviderID),
            ReplySendRoute(deliveryService: deliveryService),
        ], authorizer: LocalAPIGrantGate(grants: grants))
        return try LocalAPIUnixServer(socketURL: socketURL, router: router, peerPolicy: peerPolicy)
    }
}
