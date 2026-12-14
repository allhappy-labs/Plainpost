import Foundation
import os
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

private let nodeSearchLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "search")

/// One page of a search's Node phase through the writer core's lane (`CoreNodeClient.App.search`): the iPhone's
/// in-process core, or the Mac service's over XPC (which stamps its own Node account). A shell hands it to the runtime
/// in its `NodeClientHandle`.
public typealias CoreNodeSearchPage = @Sendable (CoreAPIV1.NodeSearch) async throws -> CoreAPIV1.ResponseEnvelope

/// The provider phase of search on both apps (phase 6 plan, decision 11; P6-n2): after the device's own index, a
/// search v2 chain on each scope account's Sync Node, run and merged by the core (`NodeSearch`, P6-n; #76). The core picks the accounts (Node-backed, in
/// node mode, in the scope; none for a mailbox scope), restarts once on `stale_cursor`, mirrors the hits the device
/// doesn't hold (outside the window) and maps them to this device's rows; this maps the app's request and the core's
/// page.
///
/// - `providerAccounts` is `NodeSearchAccounts`, a local read on the store's reader core (the iPhone's writer core,
///   the Mac app's reader core): no network.
/// - A page is `NodeSearch` through `page` (`CoreNodeSearchPage`). A failure the core didn't turn into a last page
///   itself (no client, a refused request, the service not answering) is one here: no hits, `bodySearched` false.
///   Only cancellation throws (`CancellationError`), and a page the core answered `closed` or `store_unavailable`
///   to a cancelled task is one.
public struct CoreNodeSearchPhase: MailProviderPhaseSearching {
    private let reader: @Sendable () throws -> CoreReadClient
    private let page: CoreNodeSearchPage

    public init(reader: @escaping @Sendable () throws -> CoreReadClient, page: @escaping CoreNodeSearchPage) {
        self.reader = reader
        self.page = page
    }

    /// Over the store's own reader core (`SQLiteMailStore.coreReads`).
    public init(store: SQLiteMailStore, page: @escaping CoreNodeSearchPage) {
        self.init(reader: { try store.coreReads("CoreNodeSearchPhase") }, page: page)
    }

    /// Over the store's own reader core (`SQLiteMailStore.coreReads`) and writer core (`SQLiteMailStore.nodeSearch`),
    /// used when no separate Node client handle is present (Direct-only runtimes).
    public init(store: SQLiteMailStore) {
        self.init(reader: { try store.coreReads("CoreNodeSearchPhase") }, page: { request in
            guard let result = try await store.nodeSearch(request) else {
                return CoreAPIV1.ResponseEnvelope(ok: false, error: .init(code: .storeUnavailable, message: "no writer core"))
            }
            return CoreAPIV1.ResponseEnvelope(ok: true, result: .nodeSearchResult(result))
        })
    }

    public func providerAccounts(in scope: MailSearchSelectionScope) async -> [AccountID] {
        do {
            let result = try reader().call(.nodeSearchAccounts(.init(scope: Self.scope(scope))))
            guard case .nodeSearchAccountsResult(let accounts) = result else { return [] }
            return accounts.accountIDs.map { AccountID($0) }
        } catch {
            nodeSearchLogger.notice("node_search_accounts_failed")
            return []
        }
    }

    public func page(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        let wire = CoreAPIV1.NodeSearch(
            // No Node account (#76): the core asks each scope account's own Node and merges their pages.
            nodeAccountID: nil, query: request.query, scope: Self.scope(request.scope),
            mode: request.mode == .messages ? .messages : .conversations,
            limit: min(MailSearchRequest.maximumLimit, max(1, request.limit)), cursor: request.cursor?.rawValue
        )
        let envelope: CoreAPIV1.ResponseEnvelope
        do {
            envelope = try await page(wire)
        } catch {
            if error is CancellationError || Task.isCancelled { throw CancellationError() }
            nodeSearchLogger.notice("node_search_page_failed first=\(request.cursor == nil, privacy: .public)")
            return await lastPage(request)
        }
        if envelope.ok, case .nodeSearchResult(let result)? = envelope.result {
            do {
                return try response(request, result)
            } catch {
                // A hit the app's models refuse is the core's fault: an empty last page, not half a page.
                nodeSearchLogger.error("node_search_page_unreadable")
                return await lastPage(request)
            }
        }
        if Task.isCancelled { throw CancellationError() }
        if let code = envelope.error?.code {
            nodeSearchLogger.notice("node_search_page_refused code=\(code.rawValue, privacy: .public)")
        }
        return await lastPage(request)
    }

    // MARK: Mapping

    func response(_ request: MailSearchRequest, _ result: CoreAPIV1.NodeSearchResult) throws -> MailSearchResponse {
        MailSearchResponse(
            parsedQuery: Self.parsedQuery(request), mode: request.mode, scope: request.scope,
            hits: try result.hits.map(CoreSearchMapping.hit),
            nextCursor: result.nextCursor.map(MailSearchCursor.init(rawValue:)), indexRevision: result.indexRevision,
            bodySearch: MailSearchBodySearch(
                bodySearched: result.bodySearch.bodySearched, startsChain: result.bodySearch.startsChain,
                accountIDs: result.bodySearch.accountIDs.map { AccountID($0) }, atProvider: result.bodySearch.atProvider,
                partialHistoryAccountIDs: (result.bodySearch.partialHistoryAccountIDs ?? []).map { AccountID($0) },
                truncatedAccountIDs: (result.bodySearch.truncatedAccountIDs ?? []).map { AccountID($0) },
                directSearchedAccountIDs: (result.bodySearch.directSearchedAccountIDs ?? []).map { AccountID($0) }
            )
        )
    }

    /// The core couldn't be asked: a last page over the phase's accounts that searched nothing inside messages, as
    /// the core answers a Node failure, while reporting windowed Direct accounts as partial so the Sync Settings
    /// notice still shows.
    private func lastPage(_ request: MailSearchRequest) async -> MailSearchResponse {
        let (allAccountIDs, directWindowedIDs) = providerAccountSets(in: request.scope)
        return MailSearchResponse(
            parsedQuery: Self.parsedQuery(request), mode: request.mode, scope: request.scope, hits: [], nextCursor: nil,
            indexRevision: "0",
            bodySearch: MailSearchBodySearch(
                bodySearched: false, startsChain: request.cursor == nil,
                accountIDs: allAccountIDs, atProvider: false,
                partialHistoryAccountIDs: directWindowedIDs
            )
        )
    }

    private func providerAccountSets(in scope: MailSearchSelectionScope) -> (all: [AccountID], directWindowed: [AccountID]) {
        do {
            let result = try reader().call(.nodeSearchAccounts(.init(scope: Self.scope(scope))))
            guard case .nodeSearchAccountsResult(let accounts) = result else { return ([], []) }
            return (
                accounts.accountIDs.map { AccountID($0) },
                (accounts.directWindowedAccountIDs ?? []).map { AccountID($0) }
            )
        } catch {
            nodeSearchLogger.notice("node_search_accounts_failed")
            return ([], [])
        }
    }

    /// The Node's grammar isn't the device's: the page carries the query as typed, matching everything.
    private static func parsedQuery(_ request: MailSearchRequest) -> MailSearchParsedQuery {
        MailSearchParsedQuery(expression: .matchAll, tokens: [], canonicalQuery: request.query)
    }

    private static func scope(_ scope: MailSearchSelectionScope) -> CoreAPIV1.SearchScope {
        .init(accountIDs: scope.accountIDs.map(\.rawValue), mailboxIDs: scope.mailboxIDs.map(\.rawValue))
    }
}
