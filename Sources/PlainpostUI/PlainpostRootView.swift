import PlainpostNodeTransport
import SwiftUI
import QuickLook
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCalendarPresentation

private struct PlainpostNotificationRootModifier: ViewModifier {
    let request: PlainpostNotificationOpenRequest?
    let selectedMessageID: String?
    let destination: PlainpostDestination
    let route: MailboxWorkspaceRoute
    let appear: () -> Void
    let disappear: () -> Void
    let open: (PlainpostNotificationOpenRequest) -> Void
    let attentionChanged: () -> Void

    func body(content: Content) -> some View {
        content
            .onAppear {
                appear()
                if let request { open(request) }
            }
            .onDisappear(perform: disappear)
            .onChange(of: request) { _, request in
                guard let request else { return }
                open(request)
            }
            .onChange(of: selectedMessageID) { _, _ in attentionChanged() }
            .onChange(of: destination) { _, _ in attentionChanged() }
            .onChange(of: route) { _, _ in attentionChanged() }
    }
}

public struct PlainpostAttachmentEvent: Equatable, Sendable {
    public enum Outcome: Equatable, Sendable {
        case saved(PlainpostAttachmentArtifact)
        case failed(PlainpostAttachmentFailure)
    }

    public let accountID: String?
    public let attachmentID: String
    public let operationToken: UUID
    public let outcome: Outcome

    public init(accountID: String?, attachmentID: String, operationToken: UUID, outcome: Outcome) {
        self.accountID = accountID
        self.attachmentID = attachmentID
        self.operationToken = operationToken
        self.outcome = outcome
    }
}

/// Runtime-owned, account-scoped attachment result state. This deliberately
/// avoids process-global notifications: a result is accepted only for the
/// runtime's account and the attachment operation it started.
@MainActor
public final class PlainpostAttachmentState: ObservableObject {
    public let accountID: String?
    @Published public private(set) var event: PlainpostAttachmentEvent?
    /// The attachment being opened (or downloaded first), whose tile shows a spinner until its outcome arrives.
    @Published public private(set) var openingAttachmentID: String?
    private var expectedOperation: (attachmentID: String, token: UUID)?

    public init(accountID: String?) {
        self.accountID = accountID
    }

    @discardableResult
    public func begin(attachmentID: String) -> UUID {
        try? event?.artifact?.cleanup()
        event = nil
        let token = UUID()
        expectedOperation = (attachmentID, token)
        openingAttachmentID = attachmentID
        return token
    }

    public func publish(_ event: PlainpostAttachmentEvent) {
        guard event.accountID == accountID,
              let expectedOperation,
              event.attachmentID == expectedOperation.attachmentID,
              event.operationToken == expectedOperation.token else {
            try? event.artifact?.cleanup()
            return
        }
        try? self.event?.artifact?.cleanup()
        self.event = event
        self.expectedOperation = nil
        openingAttachmentID = nil
    }

    public func clear() {
        try? event?.artifact?.cleanup()
        event = nil
        expectedOperation = nil
        openingAttachmentID = nil
    }
}

private extension PlainpostAttachmentEvent {
    var artifact: PlainpostAttachmentArtifact? {
        guard case let .saved(artifact) = outcome else { return nil }
        return artifact
    }
}
import PlainpostAI
import PlainpostAgent
import PlainpostCore
import PlainpostOperations
import PlainpostDB
import Combine

struct PlainpostRootDestinationTransition: Equatable {
    let destination: PlainpostDestination
    let settingsSection: PlainpostSettingsSection
    let dismissesSearch: Bool

    var workAreaKind: PlainpostWorkAreaKind {
        destination.workAreaKind
    }

    #if os(iOS)
    /// While first-run setup shows on the iPad, every destination but Settings opens Accounts.
    static let accountSetup = PlainpostRootDestinationTransition(
        destination: .settings,
        settingsSection: .accounts,
        dismissesSearch: true
    )
    #endif

    static func resolve(
        selectedDestination: PlainpostDestination,
        currentSettingsSection: PlainpostSettingsSection
    ) -> PlainpostRootDestinationTransition {
        PlainpostRootDestinationTransition(
            destination: selectedDestination,
            settingsSection: currentSettingsSection,
            dismissesSearch: selectedDestination.workAreaKind != .mailbox
        )
    }
}

public struct MessageLabelMenuItem: Equatable, Identifiable, Sendable {
    public let label: MailLabelDefinition
    public let sources: Set<MailLabelAssignmentSource>
    public let isExcluded: Bool
    private let ruleNames: [String: String]

    public var id: String { label.id }
    public var title: String { label.title }
    public var isEffective: Bool { !sources.isEmpty }

    public var hasUserOrSmartInboxOwnership: Bool {
        sources.contains(.user) || sources.contains(.smartInbox)
    }

    public var ruleOwnershipNames: [String] {
        sources.compactMap { source -> String? in
            guard case .rule(let ruleID) = source else { return nil }
            return ruleNames[ruleID] ?? ruleID
        }
        .sorted { lhs, rhs in
            lhs.localizedCaseInsensitiveCompare(rhs) == .orderedAscending
        }
    }

    public var ownershipHelp: String? {
        var descriptions: [String] = []
        if sources.contains(.user) {
            descriptions.append("Added manually")
        }
        if sources.contains(.smartInbox) {
            descriptions.append("Added by Smart Inbox")
        }
        let ruleDescriptions = sources.compactMap { source -> String? in
            guard case .rule(let ruleID) = source else { return nil }
            return "Added by rule: \(ruleNames[ruleID] ?? ruleID)"
        }
        descriptions.append(contentsOf: ruleDescriptions.sorted())
        return descriptions.isEmpty ? nil : descriptions.joined(separator: ", ")
    }

    init(
        label: MailLabelDefinition,
        sources: Set<MailLabelAssignmentSource>,
        isExcluded: Bool,
        ruleNames: [String: String]
    ) {
        self.label = label
        self.sources = sources
        self.isExcluded = isExcluded
        self.ruleNames = ruleNames
    }
}

public struct MessageLabelActionErrorEvent: Equatable, Identifiable, Sendable {
    public let id: UInt64
    public let message: String
}

public enum MessageLabelMenuContent: Equatable, Sendable {
    case loading
    case loadFailed
    case empty
    case items([MessageLabelMenuItem])
}

public struct MessageLabelAppearanceToken: Equatable, Hashable, Sendable {
    public let messageID: String
    fileprivate let surfaceSessionID: UInt64
    fileprivate let appearanceID: UInt64
}

private actor MessageLabelMutationSerializer {
    private struct Tail {
        let id: UInt64
        let task: Task<Bool, Never>
    }

    private var tails: [MessageLabelAppearanceToken: Tail] = [:]
    private var nextID: UInt64 = 0

    /// Runs `operation` after the appearance's earlier ones; its result, false when cancelled.
    func enqueue(
        for appearance: MessageLabelAppearanceToken,
        operation: @escaping @Sendable () async -> Bool
    ) async -> Bool {
        let predecessor = tails[appearance]?.task
        nextID &+= 1
        let id = nextID
        let task = Task {
            _ = await predecessor?.value
            guard !Task.isCancelled else { return false }
            return await operation()
        }
        tails[appearance] = Tail(id: id, task: task)
        let result = await withTaskCancellationHandler {
            await task.value
        } onCancel: {
            task.cancel()
        }
        if tails[appearance]?.id == id {
            tails[appearance] = nil
        }
        return result
    }
}

@MainActor
public final class MessageLabelActions: ObservableObject {
    typealias ItemLoader = @Sendable (MessageID) async throws -> [MessageLabelMenuItem]
    typealias Mutation = @Sendable (
        String,
        MessageID,
        Bool
    ) async throws -> Void

    @Published private var itemsByMessageID: [String: [MessageLabelMenuItem]] = [:]
    @Published public private(set) var pendingMessageIDs: Set<String> = []
    @Published public private(set) var errorEvent: MessageLabelActionErrorEvent?
    @Published public private(set) var revision: UInt64 = 0
    /// The session's undo ledger, where a label change's Undo goes (`MailLabelUndo.offer`); the session sets it.
    weak var undoLedger: UndoLedger?

    private let loadItems: ItemLoader
    private let mutate: Mutation
    private var activeSurfaceDestination: String?
    private var activeSurfaceSessionID: UInt64?
    private var activeAppearances: [String: MessageLabelAppearanceToken] = [:]
    @Published private var loadingMessageIDs: Set<String> = []
    @Published private var failedInitialLoadMessageIDs: Set<String> = []
    private var refreshGenerationByAppearance: [MessageLabelAppearanceToken: UInt64] = [:]
    private var pendingMutationCountByAppearance: [MessageLabelAppearanceToken: Int] = [:]
    private let mutationSerializer = MessageLabelMutationSerializer()
    private var nextErrorID: UInt64 = 0
    private var nextRefreshGeneration: UInt64 = 0
    private var nextSurfaceSessionID: UInt64 = 0
    private var nextAppearanceID: UInt64 = 0

    public init(
        snapshots: any MessageLabelActionSnapshotRepository,
        assignments: any MessageLabelAssignmentRepository,
        actor: Actor = Actor(
            id: "local-user",
            kind: .user,
            displayName: "Local User",
            permissions: .guiUser
        )
    ) {
        self.loadItems = { messageID in
            try await Self.loadMenuItems(snapshots: snapshots, messageID: messageID)
        }
        self.mutate = Self.assignmentMutation(assignments, actor: actor)
    }

    /// A label write straight to `assignments`.
    static func assignmentMutation(
        _ assignments: any MessageLabelAssignmentRepository,
        actor: Actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
    ) -> Mutation {
        { labelID, messageID, selected in
            try Task.checkCancellation()
            if selected {
                try assignments.establishUserLabel(
                    labelID: labelID,
                    on: messageID,
                    actor: actor
                )
            } else {
                try assignments.removeUserOrSmartInboxLabel(
                    labelID: labelID,
                    from: messageID,
                    actor: actor
                )
            }
            try Task.checkCancellation()
        }
    }

    init(snapshots: any MessageLabelActionSnapshotRepository, mutate: @escaping Mutation) {
        self.loadItems = { messageID in
            try await Self.loadMenuItems(snapshots: snapshots, messageID: messageID)
        }
        self.mutate = mutate
    }

    init(loadItems: @escaping ItemLoader, mutate: @escaping Mutation) {
        self.loadItems = loadItems
        self.mutate = mutate
    }

    public func menuItems(for messageID: String) -> [MessageLabelMenuItem] {
        itemsByMessageID[messageID] ?? []
    }

    public func menuContent(for messageID: String) -> MessageLabelMenuContent {
        if let items = itemsByMessageID[messageID] {
            return items.isEmpty ? .empty : .items(items)
        }
        if loadingMessageIDs.contains(messageID) {
            return .loading
        }
        return failedInitialLoadMessageIDs.contains(messageID) ? .loadFailed : .empty
    }

    public func isEffectivelySelected(_ labelID: String, on messageID: String) -> Bool {
        menuItems(for: messageID).first { $0.id == labelID }?.isEffective == true
    }

    public func isPending(messageID: String) -> Bool {
        pendingMessageIDs.contains(messageID)
    }

    public var cachedMessageCount: Int {
        itemsByMessageID.count
    }

    public var trackedMessageCount: Int {
        Set(itemsByMessageID.keys)
            .union(activeAppearances.keys)
            .union(loadingMessageIDs)
            .union(pendingMutationCountByAppearance.keys.map(\.messageID))
            .count
    }

    public func transitionMailboxSurface(to destination: String?) {
        guard activeSurfaceDestination != destination else { return }
        nextSurfaceSessionID &+= 1
        activeSurfaceDestination = destination
        activeSurfaceSessionID = destination == nil ? nil : nextSurfaceSessionID
        clearAppearanceState()
        errorEvent = nil
        revision &+= 1
    }

    public func beginAppearance(messageID: String) -> MessageLabelAppearanceToken? {
        guard let surfaceSessionID = activeSurfaceSessionID else { return nil }
        let previous = activeAppearances[messageID]
        if let previous {
            refreshGenerationByAppearance[previous] = nil
            pendingMutationCountByAppearance[previous] = nil
        }
        nextAppearanceID &+= 1
        let appearance = MessageLabelAppearanceToken(
            messageID: messageID,
            surfaceSessionID: surfaceSessionID,
            appearanceID: nextAppearanceID
        )
        activeAppearances[messageID] = appearance
        if previous == nil {
            itemsByMessageID[messageID] = nil
            failedInitialLoadMessageIDs.remove(messageID)
        }
        loadingMessageIDs.insert(messageID)
        publishPendingMessageIDs()
        return appearance
    }

    public func endAppearance(_ appearance: MessageLabelAppearanceToken) {
        guard activeAppearances[appearance.messageID] == appearance else { return }
        activeAppearances[appearance.messageID] = nil
        itemsByMessageID[appearance.messageID] = nil
        loadingMessageIDs.remove(appearance.messageID)
        failedInitialLoadMessageIDs.remove(appearance.messageID)
        refreshGenerationByAppearance[appearance] = nil
        pendingMutationCountByAppearance[appearance] = nil
        publishPendingMessageIDs()
    }

    public func currentAppearance(for messageID: String) -> MessageLabelAppearanceToken? {
        activeAppearances[messageID]
    }

    public func runAppearanceTask(messageID: String) async {
        guard let appearance = beginAppearance(messageID: messageID) else { return }
        defer { endAppearance(appearance) }
        await refresh(appearance)
        guard !Task.isCancelled, isCurrentAppearance(appearance) else { return }
        do {
            try await Task.sleep(for: .seconds(31_536_000))
        } catch {
            return
        }
    }

    public func invalidate() {
        guard activeSurfaceSessionID != nil else { return }
        revision &+= 1
        for appearance in activeAppearances.values {
            refreshGenerationByAppearance[appearance] = makeRefreshGeneration()
        }
    }

    public func consumeError(id: UInt64) {
        guard errorEvent?.id == id else { return }
        errorEvent = nil
    }

    public func refresh(messageID: String) async {
        guard let appearance = activeAppearances[messageID] else { return }
        _ = await refresh(
            appearance,
            failureMessage: "Unable to load labels. Try again."
        )
    }

    public func refresh(_ appearance: MessageLabelAppearanceToken) async {
        _ = await refresh(
            appearance,
            failureMessage: "Unable to load labels. Try again."
        )
    }

    public func retry(messageID: String) async {
        guard let appearance = activeAppearances[messageID] else { return }
        failedInitialLoadMessageIDs.remove(messageID)
        loadingMessageIDs.insert(messageID)
        _ = await refresh(
            appearance,
            failureMessage: "Unable to load labels. Try again."
        )
    }

    /// Puts `labelID` on `messageID` or takes it off; whether the write took. Shells change
    /// labels through `toggle`, which records only what took.
    @discardableResult
    public func setLabel(
        _ labelID: String,
        on messageID: String,
        selected: Bool
    ) async -> Bool {
        guard let appearance = activeAppearances[messageID] else { return false }
        pendingMutationCountByAppearance[appearance, default: 0] += 1
        publishPendingMessageIDs()
        defer {
            decrementPendingMutationCount(for: appearance)
            publishPendingMessageIDs()
        }
        return await mutationSerializer.enqueue(for: appearance) { [weak self] in
            await self?.performSetLabel(
                labelID,
                selected: selected,
                appearance: appearance
            ) ?? false
        }
    }

    /// A label tap on one conversation or several, on both apps (the iPhone's sheet, the Mac's
    /// palette and row menus): puts the label on (`on`) every one of `messageIDs` whose own
    /// (user or Smart Inbox) label isn't there yet, or takes it off every one that has it (or
    /// whose labels aren't loaded), and
    /// returns what took, nil when nothing did. Undo is recorded from the result, so it puts
    /// back only those conversations, and only once the change is in.
    func toggle(labelID: String, title: String, on: Bool, messageIDs: [String]) async -> MailLabelChange? {
        // A conversation whose labels aren't loaded yet takes the write: the caller's word is all
        // there is.
        let targets = messageIDs.filter { id in
            guard let item = menuItems(for: id).first(where: { $0.id == labelID }) else { return true }
            return item.hasUserOrSmartInboxOwnership != on
        }
        guard !targets.isEmpty else { return nil }
        // Every write at once; each conversation's own writes stay in order.
        let writes = targets.map { id in Task { (id, await setLabel(labelID, on: id, selected: on)) } }
        var results: Set<String> = []
        for write in writes {
            let (id, took) = await write.value
            if took { results.insert(id) }
        }
        let changed = targets.filter(results.contains)
        return changed.isEmpty ? nil : MailLabelChange(labelID: labelID, title: title, selected: on, changed: changed)
    }

    /// Loads and keeps every one of `messageIDs`' labels while the surface that shows them is
    /// up (the label sheet, the palette over a selection), all at once.
    func runAppearanceTasks(messageIDs: [String]) async {
        let tasks = messageIDs.map { id in Task { await runAppearanceTask(messageID: id) } }
        await withTaskCancellationHandler {
            for task in tasks { await task.value }
        } onCancel: {
            tasks.forEach { $0.cancel() }
        }
    }

    private func performSetLabel(
        _ labelID: String,
        selected: Bool,
        appearance: MessageLabelAppearanceToken
    ) async -> Bool {
        guard isCurrentAppearance(appearance) else { return false }
        let startingRevision = revision

        let mutationSucceeded: Bool
        do {
            try await mutate(labelID, MessageID(appearance.messageID), selected)
            mutationSucceeded = true
        } catch is CancellationError {
            return false
        } catch {
            mutationSucceeded = false
            if isCurrentAppearance(appearance, revision: startingRevision),
               !Self.isStaleDefinition(error) {
                publishError("Unable to update label. Try again.")
            }
        }
        _ = await refresh(
            appearance,
            failureMessage: mutationSucceeded
                ? "Label updated, but its latest state could not be loaded. Try again."
                : nil
        )
        return mutationSucceeded
    }

    public static func preview() -> MessageLabelActions {
        MessageLabelActions(loadItems: { _ in [] }, mutate: { _, _, _ in })
    }

    private static func loadMenuItems(
        snapshots: any MessageLabelActionSnapshotRepository, messageID: MessageID
    ) async throws -> [MessageLabelMenuItem] {
        let snapshot = try await snapshots.messageLabelActionSnapshot(for: messageID)
        guard let accountID = snapshot.accountID else { return [] }
        let sourcesByLabelID = Dictionary(grouping: snapshot.assignments, by: \.labelID).mapValues {
            Set($0.map(\.source))
        }
        let exclusions = Set(snapshot.exclusions.map(\.labelID))
        return snapshot.labels.filter { $0.scope.includes(accountID) }.map { label in
            MessageLabelMenuItem(
                label: label, sources: sourcesByLabelID[label.id] ?? [],
                isExcluded: exclusions.contains(label.id), ruleNames: snapshot.ruleNames)
        }.sorted {
            let comparison = $0.title.localizedCaseInsensitiveCompare($1.title)
            return comparison == .orderedSame ? $0.id < $1.id : comparison == .orderedAscending
        }
    }

    @discardableResult private func refresh(
        _ appearance: MessageLabelAppearanceToken, failureMessage: String?
    ) async -> Bool {
        guard isCurrentAppearance(appearance) else { return false }
        let generation = makeRefreshGeneration()
        refreshGenerationByAppearance[appearance] = generation
        let startingRevision = revision
        do {
            let items = try await loadItems(MessageID(appearance.messageID))
            guard isCurrent(
                appearance: appearance,
                generation: generation,
                revision: startingRevision
            ) else {
                return false
            }
            itemsByMessageID[appearance.messageID] = items
            loadingMessageIDs.remove(appearance.messageID)
            failedInitialLoadMessageIDs.remove(appearance.messageID)
            return true
        } catch is CancellationError {
            if isCurrentAppearance(appearance, revision: startingRevision) {
                loadingMessageIDs.remove(appearance.messageID)
            }
            return false
        } catch {
            guard isCurrent(
                appearance: appearance,
                generation: generation,
                revision: startingRevision
            ) else {
                return false
            }
            loadingMessageIDs.remove(appearance.messageID)
            if itemsByMessageID[appearance.messageID] == nil {
                failedInitialLoadMessageIDs.insert(appearance.messageID)
            }
            if let failureMessage {
                publishError(failureMessage)
            }
            return false
        }
    }

    private func isCurrent(
        appearance: MessageLabelAppearanceToken,
        generation: UInt64,
        revision: UInt64
    ) -> Bool {
        !Task.isCancelled
            && isCurrentAppearance(appearance, revision: revision)
            && refreshGenerationByAppearance[appearance] == generation
    }

    private func isCurrentAppearance(
        _ appearance: MessageLabelAppearanceToken,
        revision: UInt64? = nil
    ) -> Bool {
        activeSurfaceSessionID == appearance.surfaceSessionID
            && activeAppearances[appearance.messageID] == appearance
            && (revision == nil || self.revision == revision)
    }

    private func clearAppearanceState() {
        activeAppearances.removeAll()
        itemsByMessageID.removeAll()
        loadingMessageIDs.removeAll()
        failedInitialLoadMessageIDs.removeAll()
        refreshGenerationByAppearance.removeAll()
        pendingMutationCountByAppearance.removeAll()
        pendingMessageIDs.removeAll()
    }

    private func decrementPendingMutationCount(
        for appearance: MessageLabelAppearanceToken
    ) {
        guard let count = pendingMutationCountByAppearance[appearance] else { return }
        if count > 1 {
            pendingMutationCountByAppearance[appearance] = count - 1
        } else {
            pendingMutationCountByAppearance[appearance] = nil
        }
    }

    private func publishPendingMessageIDs() {
        pendingMessageIDs = Set(
            pendingMutationCountByAppearance.compactMap { appearance, count in
                count > 0 && isCurrentAppearance(appearance)
                    ? appearance.messageID
                    : nil
            }
        )
    }

    private func makeRefreshGeneration() -> UInt64 {
        nextRefreshGeneration &+= 1
        return nextRefreshGeneration
    }

    private func publishError(_ message: String) {
        nextErrorID &+= 1
        errorEvent = MessageLabelActionErrorEvent(id: nextErrorID, message: message)
    }

    private static func isStaleDefinition(_ error: Error) -> Bool {
        if let validationError = error as? MailLabelValidationError {
            return validationError == .unknownLabel || validationError == .outOfScopeLabel
        }
        if case .notFound = error as? PlainpostError {
            return true
        }
        return false
    }
}

#if os(macOS)
import AppKit
#elseif canImport(UIKit)
import UIKit
#endif

struct PlainpostDesignPreviewMailboxSelection: Equatable, Sendable {
    let selectedMessageID: String?
    let readerMessageID: String?

    static func resolve(
        initialReaderMessageID: String?,
        initialListSelectedMessageID: String?
    ) -> Self {
        let selectedMessageID = initialReaderMessageID
            ?? initialListSelectedMessageID
        return Self(
            selectedMessageID: selectedMessageID,
            readerMessageID: initialReaderMessageID
        )
    }
}

enum MailboxToolbarActionPlacement: Equatable, Sendable {
    case automatic

    var nativeToolbarPlacement: ToolbarItemPlacement {
        .automatic
    }
}

struct MailboxToolbarSpacingPlan: Equatable, Sendable {
    let leadingToActions: Bool
    let messageActionsToGlobal: Bool

    var identifiers: [String] {
        [
            leadingToActions ? "leading_to_actions" : nil,
            messageActionsToGlobal
                ? "message_actions_to_global"
                : nil,
        ]
        .compactMap { $0 }
    }
}

private struct ScopedLabelSourceInvalidationModifier: ViewModifier {
    let contentRevision: UInt64
    let availableMessageIDs: Set<String>
    let invalidate: (Set<String>) -> Void

    func body(content: Content) -> some View {
        content.onChange(of: contentRevision) { _, _ in
            invalidate(availableMessageIDs)
        }
    }
}

public struct PlainpostRootView: View {
    private static let standardMinimumWindowWidth: CGFloat = 900

    private static var composerWidth: CGFloat? {
        #if os(iOS)
        nil
        #else
        620
        #endif
    }

    private static var composerTrailingPadding: CGFloat {
        #if os(iOS)
        0
        #else
        56
        #endif
    }

    /// How far the toast rises while the Node's send notice shows below it.
    static let nodeNoticeClearance: CGFloat = 76

    /// The Mac composer floats above the window's bottom edge. On iOS it fills
    /// the space above the keyboard, so its Send bar stays in
    /// view while typing.
    static var composerBottomPadding: CGFloat {
        #if os(iOS)
        0
        #else
        96
        #endif
    }

    /// The Mac window's minimum height. An iOS screen is its own size: a
    /// minimum taller than the space above the keyboard, or than an iPhone in
    /// landscape, pushed the navigation bar and composer actions off screen.
    static var mailboxRootMinimumHeight: CGFloat? {
        #if os(iOS)
        nil
        #else
        640
        #endif
    }

    @Environment(\.openWindow) private var openWindow
    #if os(macOS)
    @Environment(\.openSettings) private var openSettingsWindow
    @Environment(\.appearsActive) private var appearsActive
    #endif
    @Environment(\.mailContactDirectoryModel) private var contactDirectoryModel
    @Environment(\.mailContactDirectorySnapshot) private var contactDirectorySnapshot
    @Environment(\.accessibilityReduceMotion) private var systemReduceMotion
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides
    @Environment(\.calendar) private var currentCalendar
    @Environment(\.locale) private var currentLocale
    @Environment(\.plainpostSettingsHost) private var settingsHost
    @Environment(\.mailtoRequests) private var mailtoRequests
    @Environment(\.mailDestinationRequests) private var mailDestinationRequests
    private let notificationOpenRequest: PlainpostNotificationOpenRequest?
    private let notificationOpenHandled: (UUID) -> Void
    private let calendarAuthority: (any AccountCalendar)?
    private let calendarAppDataRoot: URL
    /// The week's now (today, the hours' opening, Today); a fixed clock in acceptance tests.
    private let calendarClock: () -> Date
    private let notificationAccountInboxTokens: Set<String>
    private let notificationMessageToken: (String) -> String?
    private let notificationInboxScope: (String) -> PlainpostNotificationInboxScope?
    private let designNow: Date?
    /// The mail UI's controllers and view models. The objects below come from it: those the window draws from are
    /// held as state objects, so it observes them; the rest are read from the session and observed only by the views
    /// that show them, since each publish of an observed one re-runs the whole window (#47; `WindowObservation`).
    @StateObject private var session: MailSession
    @StateObject private var accountSetup: AccountSetupViewModel
    /// Search's own views observe it; the window draws only whether results show and the selected one.
    private var mailSearch: MailSearchViewModel { session.mailSearch }
    @StateObject private var searchWindow: MailSearchWindowObservation
    @StateObject private var approvalQueue: ApprovalQueueViewModel
    /// The held changes' waiting count, for the rail's badge and the Pending tab; their cards observe the model.
    @StateObject private var heldChangesWindow: HeldChangesWindowObservation
    /// The session's composer. `@Observable`, so it needs no state wrapper: views follow
    /// what they read of it.
    private var composer: ComposerViewModel { session.composer }
    @StateObject private var undoSendCoordinator: UndoSendCoordinator
    @StateObject private var blockSender: BlockSenderController
    @StateObject private var mute: MuteController
    @StateObject private var unsubscribe: UnsubscribeController
    private var auditLog: AuditLogViewModel { session.auditLog }
    @StateObject private var commandCenter: CommandCenterViewModel
    @StateObject private var commandSurfaces: MailboxCommandSurfaceLifecycle
    private var aiAssistant: ThreadAIAssistantViewModel { session.aiAssistant }
    /// Session-owned: pending bulk actions live in its coordinator and survive the panel closing,
    /// but if this root view (and so the runtime) is replaced, e.g. on an account switch, a bulk
    /// action still inside its 5 s Undo window is dropped with it and never runs.
    private var askMail: AskMailViewModel { session.askMail }
    @StateObject private var aiProviderSettings: AIProviderSettingsViewModel
    @StateObject private var translationSettings: TranslationLanguageSettingsViewModel
    /// The reader's translation lines observe it.
    private var threadTranslation: ThreadTranslationViewModel { session.threadTranslation }
    @StateObject private var inboxMailActions: InboxMailActionViewModel
    /// What B, ⌘K and the rail route on (`CalendarAccessProbe`, the iPhone's too).
    @State private var calendarProbe = CalendarAccessProbe()
    /// New events of this account's calendar: the form, what is on its way, and their toasts.
    @State private var calendarCreates: CalendarCreateCoordinator?
    @State private var hintCalendarFormOpen = false
    /// `calendarAuthority` for the keys and ⌘K: their closures keep the view as it first
    /// appeared, from before the authority was ready.
    @State private var currentCalendarAuthority: (any AccountCalendar)?
    /// What B or ⌘K found in the way of a new event.
    @State private var calendarAccessSheet: CalendarAccessRoute?
    /// The conversation the sheet's Retry goes back to; nothing else is held.
    @State private var calendarAccessRetry: String?
    #if os(macOS)
    @State private var calendarCommands = CalendarWorkspaceCommands()
    #endif
    /// The message whose Details sheet is open.
    @State private var messageDetails: MessageDetails?
    private var mailRules: MailRulesViewModel { session.mailRules }
    private var mailLabels: MailLabelsViewModel { session.mailLabels }
    private var mailTemplates: SnippetsViewModel { session.mailTemplates }
    /// The label menus and the label palette observe it; the window reads only its errors (`ObservedEventReader`).
    private var messageLabelActions: MessageLabelActions { session.messageLabelActions }
    /// The conversation's bar (Settings › Inbox › Customize Actions), as the iPhone's.
    @ObservedObject private var actionLayout = MailActionLayoutStore.shared
    /// Observed by `MailRefreshObservers` and the views that react to it, not by the window.
    private var storeChangeMonitor: MailStoreChangeMonitor { session.storeChangeMonitor }
    @StateObject private var messageActions: MessageActionController
    @StateObject private var inboxSnapshot: InboxViewModelSnapshotStore
    @StateObject var smartInboxActivityCoordinator: SmartInboxActivityCoordinator
    @StateObject var mailMaintenance: MailMaintenanceViewModel
    #if os(macOS)
    @StateObject private var notificationPermission = NotificationPermissionModel()
    #endif

    @StateObject private var mailbox: MailboxController
    /// The open sidebar folder's rows, when the mail list is narrowed to one account folder.
    @StateObject private var folderRows = FolderRowsModel()
    /// The Inbox's split tabs and their counts. The window observes all but the counts (`splitsWindow`); the tabs
    /// observe the counts (`SplitTabsObserver`).
    private var splitsModel: InboxSplitsModel { session.splits }
    @StateObject private var splitsWindow: InboxSplitsWindowObservation
    #if os(macOS)
    /// The split library behind `+` and ⌘K › New Split; its sheet observes it.
    @StateObject private var splitLibraryHolder: Unobserved<SplitLibraryModel>
    private var splitLibrary: SplitLibraryModel { splitLibraryHolder.value }
    /// The split sheet while it shows.
    @State private var splitLibraryRoute: SplitLibraryRoute?
    /// Get Me To Zero's sheet while it shows.
    @State private var getMeToZero: GetMeToZeroModel?
    /// The keyboard tour's coach while onboarding (or Replay the tour) runs it in this window.
    @StateObject private var tutorial = TutorialCoach(
        remindCanRunNow: { false }, inboxHasRows: { false }, isSyncing: { false }, onFinish: { _ in }
    )
    #endif
    /// Observed by `MailRefreshObservers` and the Contact pane's loader, not by the window.
    private var refreshBus: MailboxRefreshBus { session.refreshBus }
    @StateObject private var compose: ComposeCoordinator
    #if os(macOS)
    /// Where the mail was when Ask Mail's review began; nil while none shows.
    @State private var askMailReviewReturn: AskMailReviewReturn?
    /// Where the last reviewed message opened, which doesn't end the review.
    @State private var askMailReviewOpened: AskMailReviewReturn?
    #endif
    @StateObject private var searchController: SearchController
    @StateObject private var activity: MailActivityCoordinator
    /// J/K and ⌘↑/⌘↓ moved the list's selection (scrolled into view), or ↩ opens it.
    @State private var listKeyRequest: MailboxListKeyRequest?
    /// N and P: the reader steps to the next or previous message.
    @State private var readerMessageStep: ReaderMessageStep?
    /// V's palette, while it shows.
    @State private var movePalette: MovePaletteRequest?
    #if os(macOS)
    /// ?'s sheet.
    @State private var isShortcutListPresented = false
    /// R or F pressed in the list: the reply waits for the conversation to open.
    @State private var pendingKeyCompose: PendingKeyCompose?
    @State private var autoDraftMessageID: String?
    /// This window in `MailboxWindowRegistry`, which routes Send & Done's Done to it.
    @State private var mailboxWindowID = UUID()
    /// The window's single keys (E, Z, S, U, # and the rest); see `MailKeyMap`.
    @State private var mailKeyMonitor: MailKeyMonitor?
    /// J, K or ↩ for the Reminders view's rows.
    @State private var remindersKeyRequest: RemindersKeyRequest?
    @State private var mailWindowRef = WeakWindowRef()
    /// What follows marking the open conversation Done; Settings › General.
    @AppStorage(AfterDonePreference.storageKey) private var afterDonePreference: AfterDonePreference = .next
    /// Whether the shortcut hint strip shows under the mail; app-wide, toggled in the View menu.
    @AppStorage(HintStripContent.visibleStorageKey) private var hintStripVisible = true
    /// A composer has the keyboard in this window (`ComposeCommandRouting`).
    @State private var hintComposeFocused = false
    /// The keyboard is inside the Ask panel.
    @State private var hintAskPanelFocused = false
    /// Whether the folder drawer is pinned in the sidebar column; see `MailShellLayout`.
    @AppStorage(MailShellLayout.drawerPinnedKey) private var drawerPinned = false
    /// The Ask Mail panel's width, which the pinned drawer leaves room for.
    @AppStorage(AskMailPanelLayout.widthDefaultsKey) private var askMailPanelWidth = Double(AskMailPanelLayout.defaultWidth)
    /// The window's width, once measured; until then the pin setting holds.
    @State private var shellWindowWidth = CGFloat.infinity
    /// The unpinned drawer floats over the mail.
    @State private var isDrawerOverlayPresented = false
    /// Where the rail's Mail goes back to: the last mail the list showed.
    @State private var railMailSelection: MailDrawerItem = .destination(.allInboxes)
    /// Drafts shows only the drafts whose Send didn't go out: the drawer's Not Sent.
    @State private var savedDraftsFilter = SavedDraftsFilter()
    /// How many saved drafts in the drawer's scope didn't go out (Not Sent's count).
    @State private var notSentCount = 0
    /// The drawer's account scope, a raw `MailAccountScope`; see `currentAccountScope`.
    @SceneStorage("Mail.accountScope") private var accountScopeRawValue = MailAccountScope.all.rawValue
    #endif
    @State private var selectedSettingsDestination: PlainpostSettingsDestination?
    @State private var selectedApprovalFilter: ApprovalQueueFilter
    @State private var selectedApprovalRequestID: String?
    #if os(iOS)
    @State private var compactMailboxColumn: NavigationSplitViewColumn = .detail
    #endif
    @State private var enablingMailboxPath: String?
    #if os(macOS)
    /// Whether the right panel is open; kept per window across relaunches.
    @SceneStorage(MailRightPanelModel.openStorageKey) private var isAIInspectorPresented = false
    /// Which slot the right panel shows when it is on Ask Mail's side; kept per window.
    @SceneStorage(MailRightPanelModel.slotStorageKey) private var rightPanelSlot: MailRightPanelSlot = .ask
    /// Whether the mail's context column shows beside the list and an open conversation in a
    /// wide window; closing it turns this off for every window (`MailContextColumn`).
    @AppStorage(MailContextColumn.preferenceStorageKey) private var prefersMailContextColumn = true
    @AppStorage(ThreadSummarySetting.key) private var showsSummaryLine = true
    @State private var autoDoneStatus: String?
    /// The Contact pane's mail as last read; observed by its loader, not the window.
    @State private var contactActivity = ContactActivityStore()
    /// The selected list row's sender, for the context column beside the list: read once per
    /// selection, since the conversation itself loads only when it opens.
    @State private var selectedRowSender: ContactPaneSender?
    /// Someone picked in the reader's header (the name, or the People popover) for the Contact
    /// pane, over the focused message's sender while that message stays focused.
    @State private var pickedContact: (contextMessageID: String?, person: ContactPaneSender)?
    #else
    @State private var isAIInspectorPresented = false
    #endif
    /// The rows' menu closures, one object for the window's life (`MailRowMenuActions`).
    @State private var rowMenuActions = MailRowMenuActions()
    /// Which pane the one inspector shows; see `MailInspectorSlot`.
    @State private var inspectorSlot: MailInspectorSlot = .askMail
    /// iPad: the ✦ popover, opened from the reader toolbar and anchored to the detail column.
    @State private var conversationAIPopoverState = ConversationAIPopoverState()
    /// iPad: Edit in Compose waits for the popover to close.
    @State private var pendingConversationAICompose: ComposeRequest?
    #if os(iOS)
    @State private var isAccountSetupRequired: Bool
    #else
    /// The window's onboarding: while it shows pages, they replace the mail shell.
    private let onboarding: OnboardingModel?
    private let onboardingAIServices: OnboardingAIModel.Services?
    #endif
    @State private var messageOpenDiagnostic: String?
    @State private var attachmentArtifact: PlainpostAttachmentArtifact?
    @State private var notificationAttentionSourceID = UUID()
    @State private var notificationAccountInboxScope: PlainpostNotificationInboxScope?
    /// Thread context retained while an invitation's occurrence is shown in Calendar.
    @State private var calendarReturn: ThreadCalendarReturn?
    @State private var invitationScrollMessageID: String?
    @StateObject private var attachmentState: PlainpostAttachmentState
    @StateObject private var nodeMailModeStatus: NodeMailModeStatusModel

    private var configureAIAssistant: (ThreadAIAssistantViewModel, String) -> Void { session.configureAIAssistant }
    private var configureAskMail: (AskMailViewModel, String) -> Void { session.configureAskMail }
    private var configureThreadTranslation: (ThreadTranslationViewModel, String) -> Void {
        session.configureThreadTranslation
    }
    private var aiGenerationAvailable: () -> Bool { session.aiGenerationAvailable }
    private var invalidateInboxSnapshotHandler: () -> Void { session.invalidateInboxSnapshot }
    private var openAttachment: (MailAttachment) async -> Void { session.openAttachment }
    private var deviceAccount: DeviceAccountModel? { session.deviceAccount }
    private var nodeSettings: SyncNodeSettingsViewModel? { session.nodeSettings }

    private var reduceMotion: Bool {
        previewOverrides.reduceMotion ?? systemReduceMotion
    }

    /// The root's own inputs, none of which needs the session: its first-render view state and
    /// the values its parent recomputes on every render (the calendar authority, notification
    /// scoping). Building them never builds a session.
    struct Inputs {
        var settingsSection: PlainpostSettingsSection = .ai
        var approvalFilter: ApprovalQueueFilter = .pending
        #if os(iOS)
        var isAccountSetupRequired = false
        #else
        var onboarding: OnboardingModel?
        var onboardingAIServices: OnboardingAIModel.Services?
        #endif
        var showsAIInspector = false
        var designNow: Date?
        var calendarAuthority: (any AccountCalendar)?
        var calendarAppDataRoot: URL = PlainpostAppRuntimeConfiguration.defaultDatabaseURL().deletingLastPathComponent()
        var calendarClock: () -> Date = Date.init
        var notificationAccountInboxTokens: Set<String> = []
        var notificationMessageToken: (String) -> String? = {
            NotificationOpaqueIdentities.messageToken(for: $0)
        }
        var notificationInboxScope: (String) -> PlainpostNotificationInboxScope? = { _ in nil }

        /// The settings section the root opens on.
        static func settingsSection(
            initial: PlainpostSettingsSection?,
            destination: PlainpostDestination?,
            needsFirstAccount: Bool
        ) -> PlainpostSettingsSection {
            initial
                ?? (needsFirstAccount ? .accounts : .ai)
        }
    }

    /// Owns `session`, which is built only when SwiftUI first installs this view: a parent
    /// re-render that re-creates the root never builds another.
    init(
        session: @autoclosure @escaping () -> MailSession,
        notificationOpenRequest: PlainpostNotificationOpenRequest? = nil,
        notificationOpenHandled: @escaping (UUID) -> Void = { _ in },
        inputs: Inputs = Inputs()
    ) {
        // Lazy, so the session is built when SwiftUI installs the first of these state objects,
        // and every other one shares it. A re-init evaluates none of them.
        lazy var s = session()
        self._session = StateObject(wrappedValue: s)
        self._mailbox = StateObject(wrappedValue: s.mailbox)
        self._splitsWindow = StateObject(wrappedValue: InboxSplitsWindowObservation(s.splits))
        #if os(macOS)
        self._splitLibraryHolder = StateObject(wrappedValue: Unobserved(SplitLibraryModel(splits: s.splits)))
        #endif
        self._messageActions = StateObject(wrappedValue: s.actions)
        self._compose = StateObject(wrappedValue: s.compose)
        self._searchController = StateObject(wrappedValue: s.search)
        self._activity = StateObject(wrappedValue: s.activity)
        self._inboxSnapshot = StateObject(wrappedValue: s.inboxSnapshot)
        self._accountSetup = StateObject(wrappedValue: s.accountSetup)
        self._searchWindow = StateObject(wrappedValue: MailSearchWindowObservation(s.mailSearch))
        self._approvalQueue = StateObject(wrappedValue: s.approvalQueue)
        self._heldChangesWindow = StateObject(wrappedValue: HeldChangesWindowObservation(s.heldChanges))
        self._undoSendCoordinator = StateObject(wrappedValue: s.undoSend)
        self._blockSender = StateObject(wrappedValue: s.blockSender)
        self._mute = StateObject(wrappedValue: s.mute)
        self._unsubscribe = StateObject(wrappedValue: s.unsubscribe)
        self._commandCenter = StateObject(wrappedValue: s.commandCenter)
        self._commandSurfaces = StateObject(wrappedValue: s.commandSurfaces)
        self._aiProviderSettings = StateObject(wrappedValue: s.aiProviderSettings)
        self._translationSettings = StateObject(wrappedValue: s.translationSettings)
        self._inboxMailActions = StateObject(wrappedValue: s.inboxMailActions)
        self._smartInboxActivityCoordinator = StateObject(wrappedValue: s.smartInboxActivity)
        self._mailMaintenance = StateObject(wrappedValue: s.maintenance)
        self._attachmentState = StateObject(wrappedValue: s.attachmentState)
        self._nodeMailModeStatus = StateObject(wrappedValue: s.nodeStatus)
        self.notificationOpenRequest = notificationOpenRequest
        self.notificationOpenHandled = notificationOpenHandled
        self.calendarAuthority = inputs.calendarAuthority
        self.calendarAppDataRoot = inputs.calendarAppDataRoot
        self.calendarClock = inputs.calendarClock
        self.notificationAccountInboxTokens = inputs.notificationAccountInboxTokens
        self.notificationMessageToken = inputs.notificationMessageToken
        self.notificationInboxScope = inputs.notificationInboxScope
        self.designNow = inputs.designNow
        self._selectedSettingsDestination = State(initialValue: .section(inputs.settingsSection))
        self._selectedApprovalFilter = State(initialValue: inputs.approvalFilter)
        self._selectedApprovalRequestID = State(initialValue: nil)
        #if os(macOS)
        // The injected value is the default, so tests and the design preview see it; a restored
        // window keeps what it had.
        self._isAIInspectorPresented = SceneStorage(wrappedValue: inputs.showsAIInspector, MailRightPanelModel.openStorageKey)
        #else
        self._isAIInspectorPresented = State(initialValue: inputs.showsAIInspector)
        #endif
        #if os(iOS)
        self._isAccountSetupRequired = State(initialValue: inputs.isAccountSetupRequired)
        #else
        self.onboarding = inputs.onboarding
        self.onboardingAIServices = inputs.onboardingAIServices
        #endif
        self._messageOpenDiagnostic = State(initialValue: nil)
    }

    public init(
        viewModel: InboxViewModel = .placeholder(),
        accountSetup: AccountSetupViewModel = .preview(),
        deviceAccount: DeviceAccountModel? = nil,
        mailSearch: MailSearchViewModel = .designTips(),
        approvalQueue: ApprovalQueueViewModel = .preview(),
        composer: ComposerViewModel = .preview(),
        undoSendCoordinator: UndoSendCoordinator? = nil,
        auditLog: AuditLogViewModel = .preview(),
        commandCenter: CommandCenterViewModel = .preview(),
        aiAssistant: ThreadAIAssistantViewModel = .preview(),
        askMail: AskMailViewModel = .preview(),
        aiProviderSettings: AIProviderSettingsViewModel = .production(),
        translationSettings: TranslationLanguageSettingsViewModel? = nil,
        threadTranslation: ThreadTranslationViewModel? = nil,
        inboxMailActions: InboxMailActionViewModel = .preview(),
        nodeSettings: SyncNodeSettingsViewModel? = nil,
        nodeMailModeStatus: NodeMailModeStatusModel? = nil,
        attachmentState: PlainpostAttachmentState? = nil,
        mailRules: MailRulesViewModel = .preview(),
        mailLabels: MailLabelsViewModel = .preview(),
        mailTemplates: SnippetsViewModel = .preview(),
        messageLabelActions: MessageLabelActions = .preview(),
        openMessage: @escaping (String) async throws -> Void = { _ in },
        openAttachment: @escaping (MailAttachment) async -> Void = { _ in },
        loadForwardAttachments: @escaping (String) async -> (attachments: [DraftAttachment], unavailable: [String]) = { _ in ([], []) },
        initialDestination: PlainpostDestination? = nil,
        initialSettingsSection: PlainpostSettingsSection? = nil,
        initialApprovalFilter: ApprovalQueueFilter = .pending,
        initialSelectedMessageID: String? = nil,
        notificationOpenRequest: PlainpostNotificationOpenRequest? = nil,
        notificationOpenHandled: @escaping (UUID) -> Void = { _ in },
        onAccountSetupConnected: @escaping (AccountID) -> Void = { _ in },
        notificationAccountInboxTokens: Set<String> = [],
        notificationMessageToken: @escaping (String) -> String? = {
            NotificationOpaqueIdentities.messageToken(for: $0)
        },
        notificationInboxScope: @escaping (String) -> PlainpostNotificationInboxScope? = { _ in nil },
        showsSearch: Bool = false,
        showsComposer: Bool = false,
        showsAIInspector: Bool = false,
        composerPresentationPolicy: ComposerPresentationPolicy = .embedded,
        viewModelProvider: ((String?) async -> InboxViewModel)? = nil,
        loadMoreViewModelProvider: ((String?) async -> InboxViewModel)? = nil,
        invalidateInboxSnapshot: @escaping () -> Void = {},
        configureAIAssistant: @escaping (ThreadAIAssistantViewModel, String) -> Void = { _, _ in },
        configureAskMail: @escaping (AskMailViewModel, String) -> Void = { _, _ in },
        configureThreadTranslation: @escaping (ThreadTranslationViewModel, String) -> Void = { _, _ in },
        refreshMailSearchMailboxes: @escaping (Bool) async -> Void = { _ in },
        refreshSmartInbox: @escaping (
            String,
            PlainpostSmartInboxRunMode,
            String?
        ) async throws -> String = { _, _, _ in "Up to date" },
        aiGenerationAvailable: (() -> Bool)? = nil,
        allowsMailboxMutations: @escaping () -> Bool = { true },
        mailSyncCoordinator: MailSyncCoordinator = MailSyncCoordinator(),
        smartInboxActivityJob: @escaping () -> PlainpostDurableJob? = { nil },
        activeSmartInboxRerunJob: (() -> PlainpostDurableJob?)? = nil,
        pauseSmartInboxJob: @escaping (String) throws -> Void = { _ in },
        resumeSmartInboxJob: @escaping (String) async throws -> Void = { _ in },
        calendarAuthority: (any AccountCalendar)? = nil,
        calendarAppDataRoot: URL = PlainpostAppRuntimeConfiguration.defaultDatabaseURL().deletingLastPathComponent(),
        calendarClock: @escaping () -> Date = Date.init,
        composerActivity: PlainpostComposerActivity? = nil
    ) {
        self.init(
            session: MailSession.make(
                viewModel: viewModel,
                accountSetup: accountSetup,
                deviceAccount: deviceAccount,
                mailSearch: mailSearch,
                approvalQueue: approvalQueue,
                composer: composer,
                undoSendCoordinator: undoSendCoordinator,
                auditLog: auditLog,
                commandCenter: commandCenter,
                aiAssistant: aiAssistant,
                askMail: askMail,
                aiProviderSettings: aiProviderSettings,
                translationSettings: translationSettings,
                threadTranslation: threadTranslation,
                inboxMailActions: inboxMailActions,
                nodeSettings: nodeSettings,
                nodeMailModeStatus: nodeMailModeStatus,
                attachmentState: attachmentState,
                mailRules: mailRules,
                mailLabels: mailLabels,
                mailTemplates: mailTemplates,
                messageLabelActions: messageLabelActions,
                openMessage: openMessage,
                openAttachment: openAttachment,
                loadForwardAttachments: loadForwardAttachments,
                initialDestination: initialDestination,
                initialSelectedMessageID: initialSelectedMessageID,
                onAccountSetupConnected: onAccountSetupConnected,
                showsSearch: showsSearch,
                showsComposer: showsComposer,
                composerPresentationPolicy: composerPresentationPolicy,
                commitDelay: MessageActionController.rootCommitDelay,
                viewModelProvider: viewModelProvider,
                loadMoreViewModelProvider: loadMoreViewModelProvider,
                invalidateInboxSnapshot: invalidateInboxSnapshot,
                configureAIAssistant: configureAIAssistant,
                configureAskMail: configureAskMail,
                configureThreadTranslation: configureThreadTranslation,
                refreshMailSearchMailboxes: refreshMailSearchMailboxes,
                refreshSmartInbox: refreshSmartInbox,
                aiGenerationAvailable: aiGenerationAvailable,
                allowsMailboxMutations: allowsMailboxMutations,
                mailSyncCoordinator: mailSyncCoordinator,
                smartInboxActivityJob: smartInboxActivityJob,
                activeSmartInboxRerunJob: activeSmartInboxRerunJob,
                pauseSmartInboxJob: pauseSmartInboxJob,
                resumeSmartInboxJob: resumeSmartInboxJob,
                composerActivity: composerActivity
            ),
            notificationOpenRequest: notificationOpenRequest,
            notificationOpenHandled: notificationOpenHandled,
            inputs: Inputs(
                settingsSection: initialSettingsSection,
                destination: initialDestination,
                approvalFilter: initialApprovalFilter,
                viewModel: viewModel,
                showsAIInspector: showsAIInspector,
                calendarAuthority: calendarAuthority,
                calendarAppDataRoot: calendarAppDataRoot,
                calendarClock: calendarClock,
                notificationAccountInboxTokens: notificationAccountInboxTokens,
                notificationMessageToken: notificationMessageToken,
                notificationInboxScope: notificationInboxScope
            )
        )
    }

    @_spi(DesignPreview)
    public init(
        viewModel: InboxViewModel,
        aiAssistant: ThreadAIAssistantViewModel,
        initialSelectedMessageID: String? = nil,
        initialListSelectedMessageID: String? = nil,
        composerPresentationPolicy: ComposerPresentationPolicy = .embedded,
        designNow: Date?,
        smartInboxActivityPresentation: SmartInboxActivityPresentation? = nil
    ) {
        self.init(
            session: Self.makeDesignPreviewSession(
                viewModel: viewModel,
                aiAssistant: aiAssistant,
                initialSelectedMessageID: initialSelectedMessageID,
                initialListSelectedMessageID: initialListSelectedMessageID,
                composerPresentationPolicy: composerPresentationPolicy,
                smartInboxActivityPresentation: smartInboxActivityPresentation
            ),
            inputs: Inputs(
                settingsSection: nil,
                destination: nil,
                viewModel: viewModel,
                designNow: designNow
            )
        )
    }

    /// The design preview's session: preview view models around the requested list selection
    /// and reader route, a preview Smart Inbox activity, and maintenance that never runs.
    private static func makeDesignPreviewSession(
        viewModel: InboxViewModel,
        aiAssistant: ThreadAIAssistantViewModel,
        initialSelectedMessageID: String?,
        initialListSelectedMessageID: String?,
        composerPresentationPolicy: ComposerPresentationPolicy,
        smartInboxActivityPresentation: SmartInboxActivityPresentation?
    ) -> MailSession {
        let selection = PlainpostDesignPreviewMailboxSelection.resolve(
            initialReaderMessageID: initialSelectedMessageID,
            initialListSelectedMessageID: initialListSelectedMessageID
        )
        let context = MailboxListContext.mailbox(destination: .smartInbox)
        var navigation = MailboxWorkspaceNavigationState(initialContext: context)
        if let readerMessageID = selection.readerMessageID {
            navigation.openReader(messageID: readerMessageID, from: context)
        }
        let aiProviderSettings = AIProviderSettingsViewModel.production()
        let fallbackProviderIdentity = Self.translationProviderIdentity(
            providerID: aiProviderSettings.selectedProviderID
        )
        let smartInboxActivity = SmartInboxActivityCoordinator(
            previewPresentation: smartInboxActivityPresentation
        )
        #if os(iOS)
        let initialDestination: PlainpostDestination = viewModel.needsFirstAccount ? .settings : .smartInbox
        #else
        let initialDestination = PlainpostDestination.smartInbox
        #endif
        return MailSession(
            inbox: viewModel,
            inboxProvider: nil,
            loadMoreInboxProvider: nil,
            initialDestination: initialDestination,
            initialSelectedMessageID: selection.selectedMessageID,
            initialNavigation: navigation,
            directory: MailboxDirectoryModel(load: { [] }),
            recipientSuggestions: RecipientSuggestionProvider(contacts: .unavailable(), correspondents: { [] }),
            accountSetup: .preview(),
            deviceAccount: nil,
            mailSearch: .designTips(),
            approvalQueue: .preview(),
            composer: .preview(),
            undoSend: UndoSendCoordinator(sender: UnconfiguredDirectComposerSender()),
            auditLog: .preview(),
            commandCenter: .preview(),
            aiAssistant: aiAssistant,
            askMail: .preview(),
            conversationAskMail: .preview(),
            aiProviderSettings: aiProviderSettings,
            translationSettings: TranslationLanguageSettingsViewModel(
                options: [
                    TranslationLanguageOption(
                        id: TranslationLanguageCatalog.defaultLanguageID,
                        localizedName: "English"
                    ),
                ]
            ),
            threadTranslation: ThreadTranslationViewModel(
                handler: UnconfiguredThreadTranslationHandler(
                    providerID: fallbackProviderIdentity.providerID,
                    modelID: fallbackProviderIdentity.modelID
                )
            ),
            inboxMailActions: .preview(),
            nodeSettings: nil,
            nodeStatus: .inactive(),
            attachmentState: PlainpostAttachmentState(accountID: nil),
            mailRules: .preview(),
            mailLabels: .preview(),
            messageLabelActions: .preview(),
            smartInboxActivity: smartInboxActivity,
            maintenance: MailMaintenanceViewModel(
                accountSetup: .connectedPreview(),
                smartInboxActivity: smartInboxActivity,
                activeRerunJob: {
                    smartInboxActivity.isRerunActive
                        ? smartInboxActivity.job
                        : nil
                },
                selectedProviderID: { "foundation" },
                rerun: { _, _, _ in "Up to date" }
            ),
            composerActivity: nil,
            composerPresentationPolicy: composerPresentationPolicy,
            commitDelay: MessageActionController.rootCommitDelay,
            showsComposer: false,
            showsSearch: false,
            ownAddresses: { [] },
            loadForwardAttachments: { _ in ([], []) },
            openMessage: { _ in },
            openAttachment: { _ in },
            invalidateInboxSnapshot: {},
            refreshMailSearchMailboxes: { _ in },
            runSmartInbox: { _, _, _ in "Up to date" },
            aiGenerationAvailable: { PlainpostAIGenerationPolicy.current },
            allowsMailboxMutations: { true },
            configureAIAssistant: { _, _ in },
            configureAskMail: { _, _ in },
            configureThreadTranslation: { _, _ in },
            onAccountSetupConnected: { _ in },
            accountForMessage: { _ in nil },
            loadFolderRows: { _, _, _, _, _ in .empty }
        )
    }

    private var isSmartInboxRerunActive: Bool {
        mailMaintenance.isRerunActive
    }

    /// The mail the list shows: the notification inbox scope applied, narrowed to the open
    /// folder's or Starred's rows.
    private var listViewModel: InboxViewModel {
        let combined = notificationAccountInboxScope?.apply(to: inboxSnapshot.model)
            ?? inboxSnapshot.model
        // A sidebar folder narrows the list to that account folder's rows; Starred to the
        // starred conversations of every account.
        return mailbox.selectedRowsSource == nil
            ? combined
            : combined.narrowed(
                toFolderRows: folderRows.listRows(
                    for: mailbox.selectedRowsSource, split: mailbox.accountInboxSplit,
                    hiding: session.actions.overlayState.overlays
                ),
                hasMore: folderRows.hasMore
            )
    }

    /// Older-mail footer, trigger and load routing for the shown list (shared with `MobileMailboxListScreen`).
    /// The Mac has no offline signal of its own: a call that can't reach the server shows the failed row.
    private var listOlderMail: MailListOlderMail {
        let backing: MailListOlderMail.Backing = if let source = mailbox.selectedRowsSource {
            .folder(source: source, split: mailbox.accountInboxSplit)
        } else {
            .snapshot(destination: mailbox.selectedDestination, suppressed: notificationAccountInboxScope != nil)
        }
        return MailListOlderMail(backing: backing, folderRows: folderRows, inboxSnapshot: inboxSnapshot, isOffline: false)
    }

    public var body: some View {
        #if os(macOS)
        if let onboarding {
            OnboardingGate(model: onboarding) {
                OnboardingView(
                    model: onboarding,
                    accountSetup: accountSetup,
                    nodeAccountPage: deviceAccount?.nodeAccountPage,
                    aiSettings: aiProviderSettings,
                    aiServices: onboardingAIServices,
                    splits: splitsModel,
                    notificationPermission: notificationPermission
                )
                // The shell has its own hook; while the pages show, the Sync step's Turn on and a
                // resume at launch present here.
                .plainpostSyncTurnOn(settingsHost.plainpostSync)
            } shell: {
                mailShell
            }
        } else {
            mailShell
        }
        #else
        mailShell
        #endif
    }

    /// Search, over the whole window or in the work area.
    private func mailSearchWorkspace(besideRail: Bool = false) -> some View {
        MailSearchWorkspace(
            viewModel: mailSearch,
            close: searchController.close,
            openResult: { searchController.open($0, closesSearch: true) },
            askMail: searchController.askMailAction,
            openSyncSettings: searchController.openSyncSettings,
            besideRail: besideRail
        )
        .id(searchController.presentationGeneration)
        .transition(
            reduceMotion
                ? .opacity
                : .opacity.combined(with: .scale(scale: 0.995))
        )
    }

    /// On the Mac, search takes the work area and keeps the rail, the pinned drawer and the hint
    /// strip, as the mail list does; elsewhere it takes the window.
    private var searchSitsInShell: Bool {
        #if os(macOS)
        PlainpostRootWorkspacePresentation.resolve(for: mailbox.selectedDestination.workAreaKind) == .sidebarAndWorkspace
        #else
        false
        #endif
    }

    /// The Mac work area: search while it is open, else the mail (or the calendar).
    @ViewBuilder
    private func workspaceOrSearch(viewModel: InboxViewModel) -> some View {
        if searchController.isPresented {
            #if os(macOS)
            // In the title bar band, as the mail list's header is, so the two line up.
            mailSearchWorkspace(besideRail: !shellLayout.showsPinnedDrawer)
                .mailTitleBarBand()
            #else
            mailSearchWorkspace()
            #endif
        } else {
            mailboxWorkspace(viewModel: viewModel)
        }
    }

    /// The mail window: rail, drawer, list and reader, and everything floating over them.
    @ViewBuilder
    private var mailShell: some View {
        let viewModel = listViewModel
        let availableMessageIDs = Set(
            viewModel.rows(for: mailbox.selectedDestination).map(\.id)
        )

        ZStack(alignment: .bottomTrailing) {
            Group {
                if searchController.isPresented && !searchSitsInShell {
                    mailSearchWorkspace()
                } else {
                    mailboxSplitView(viewModel: viewModel)
                }
            }
            #if os(macOS)
            // The traffic lights centre in the window's 44 pt title bar band, above the rail.
            .mailWindowTrafficLights()
            #endif
            .disabled(commandSurfaces.isPresented || movePalette != nil)
            .accessibilityHidden(commandSurfaces.isPresented || movePalette != nil)
            // Under a palette no list row keeps the hover it had when the palette opened.
            .environment(
                \.mailAccessibilityPreviewOverrides,
                commandSurfaces.isPresented || movePalette != nil
                    ? previewOverrides.suppressingRowHover() : previewOverrides
            )

            #if os(iOS)
            if compose.isPresented {
                ComposerWindow(
                    viewModel: composer,
                    aiMenu: session.composeAIMenu,
                    close: { compose.isPresented = false }
                )
                .alert("This account was removed", isPresented: Binding(
                    get: { compose.asksToDiscardRemovedAccountDraft },
                    set: { if !$0 { compose.asksToDiscardRemovedAccountDraft = false } }
                )) {
                    Button("Discard Draft", role: .destructive) { compose.discardRemovedAccountDraft() }
                    Button("Keep", role: .cancel) {}
                } message: {
                    Text("This draft can't be sent from an account that's no longer on this device.")
                }
                .frame(width: Self.composerWidth)
                .padding(.trailing, Self.composerTrailingPadding)
                .padding(.bottom, Self.composerBottomPadding)
                .transition(reduceMotion ? .opacity : .scale(scale: 0.97).combined(with: .opacity))
                .onChange(of: composer.isSendScheduled) { _, isScheduled in
                    if isScheduled {
                        compose.isPresented = false
                    }
                }
            }
            #endif

            // The window's one toast (Done · Undo, Muted · Undo, Undo Send, Scheduled, an event created…): the newest
            // only, at the bottom centre of the mail window, above the hint strip.
            PlainpostToastSlot(presenter: session.toasts)
                .frame(maxWidth: 420)
                .padding(PlainpostTokens.Spacing.xl)
                // Above the Node's send notice, which shares the bottom.
                .padding(.bottom, undoSendCoordinator.snackbarState == nil && nodeMailModeStatus.notice != nil
                         ? Self.nodeNoticeClearance : 0)
                .padding(.bottom, toastHintStripClearance)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottom)
                .zIndex(11)

            #if os(macOS)
            if let calendarCreates {
                CalendarCreateToastHost(
                    coordinator: calendarCreates,
                    toasts: session.toastFeed,
                    formChanged: { hintCalendarFormOpen = $0 },
                    noticeChanged: { showCalendarNotice($0) },
                    showCalendar: { selectRailItem(.calendar) }
                )
            }
            #endif

            if undoSendCoordinator.snackbarState == nil, let notice = nodeMailModeStatus.notice {
                NodeSendOutcomeNoticeView(notice: notice) {
                    nodeMailModeStatus.dismissNotice()
                }
                .frame(maxWidth: 460)
                .padding(PlainpostTokens.Spacing.xl)
                // Clear of the hint strip, as the other toasts are.
                .padding(.bottom, toastHintStripClearance)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottom)
                .transition(reduceMotion ? .opacity : .move(edge: .bottom).combined(with: .opacity))
                .zIndex(10)
            }

            if commandCenter.isPresented {
                PlainpostPaletteScrim(close: commandCenter.close)
                    .zIndex(20)

                CommandCenterPanel(
                    viewModel: commandCenter,
                    onExecute: handleCommandCenterCommand
                )
                .transition(reduceMotion ? .opacity : .scale(scale: 0.98).combined(with: .opacity))
                .plainpostPalettePlacement()
                .zIndex(21)
            }

            if commandSurfaces.labelCommandCenter.isPresented {
                PlainpostPaletteScrim(close: { commandSurfaces.closeLabels(restoringFocus: true) })
                    .zIndex(20)

                MessageLabelCommandCenterPanel(
                    viewModel: commandSurfaces.labelCommandCenter,
                    labelActions: messageLabelActions,
                    reduceMotion: reduceMotion,
                    onClose: {
                        commandSurfaces.closeLabels(restoringFocus: true)
                    }
                )
                .transition(
                    MailboxCommandSurfaceTransition
                        .resolve(reduceMotion: reduceMotion)
                        .swiftUITransition
                )
                .plainpostPalettePlacement()
                .zIndex(21)
            }

            if let request = movePalette {
                PlainpostPaletteScrim(close: { movePalette = nil })
                    .zIndex(20)

                MovePalettePanel(
                    folders: request.folders,
                    contextLine: request.contextLine,
                    reduceMotion: reduceMotion,
                    move: { folder in
                        movePalette = nil
                        move(request, to: folder)
                    },
                    close: { movePalette = nil }
                )
                .transition(MailboxCommandSurfaceTransition.resolve(reduceMotion: reduceMotion).swiftUITransition)
                .plainpostPalettePlacement()
                .zIndex(21)
            }

        }
        .frame(
            minWidth: Self.minimumWindowWidth(showsAIInspector: isAIInspectorPresented),
            maxWidth: Self.mailboxRootMaximumWidth,
            minHeight: Self.mailboxRootMinimumHeight,
            maxHeight: Self.mailboxRootMaximumHeight,
            alignment: .topLeading
        )
        .toolbarRole(.editor)
        #if os(macOS)
        .tint(PlainpostTokens.Palette.accent)
        #endif
        .modifier(ReplyDraftKeysModifier(markers: session.replyDrafts, compose: compose))
        #if os(macOS)
        .modifier(AutoDoneStatusReader(host: session.autoDone, status: $autoDoneStatus))
        #endif
        // One object for the rows' menu closures, the same between updates (#47).
        .environment(\.mailRowMenuActions, rowMenuActions.connected(
            moveDestinations: { [session, mailbox] messageID in
                session.moveDestinations(forMessageID: messageID, excluding: mailbox.selectedFolder?.path ?? (mailbox.showsStarred || mailbox.showsDone || mailbox.showsMuted || mailbox.shownLabelID != nil ? session.menuMailboxPath(of: messageID, shownIn: nil) : "INBOX"))
            },
            spamAction: { [session, mailbox] messageID in
                session.spamRowAction(forMessageID: messageID, shownIn: mailbox.selectedFolder?.path)
            },
            notDone: rowNotDoneHandler, unmute: rowUnmuteHandler
        ))
        .environment(\.mailSnoozeActions, session.snoozeRowActions)
        #if os(macOS)
        .modifier(AutoDraftWiring(card: session.autoDraftCard, markers: session.autoDraftMarkers, lastMessageID: readerLastMessageID, shownMessageID: $autoDraftMessageID))
        // Leaving a thread sets its inline reply aside (Continue Draft brings it back). A
        // reload whose snapshot briefly lacks the thread (a failed or stale read publishes an
        // empty one) doesn't count; the selection being cleared does.
        .onChange(of: readerThreadKey) { _, key in
            guard let change = ComposeCoordinator.readerChange(
                threadKey: key, selectionCleared: mailbox.selectedMessageID == nil
            ) else { return }
            Task { await compose.readerShowsThread(change) }
        }
        .onChange(of: mailbox.selectedMessageID) { _, selected in
            guard selected == nil else { return }
            Task { await compose.readerShowsThread(nil) }
        }
        // R or F from the list replies once the conversation opened and its thread shows.
        .onChange(of: mailbox.mailboxNavigation.route) { _, route in
            fulfilPendingKeyCompose()
            // Back on the list, a row has the keys.
            if case .list = route { focusListIfSettled() }
        }
        .onChange(of: readerThreadKey) { _, _ in fulfilPendingKeyCompose() }
        .sheet(isPresented: $isShortcutListPresented) {
            ShortcutListSheet(close: { isShortcutListPresented = false })
        }
        .sheet(item: $splitLibraryRoute) { route in
            SplitLibrarySheet(library: splitLibrary, route: route, close: { splitLibraryRoute = nil })
        }
        .sheet(item: $getMeToZero, onDismiss: { onboarding?.getMeToZeroDismissed() }) { model in
            GetMeToZeroSheet(model: model, dismiss: { getMeToZero = nil })
        }
        // Onboarding's tour (or Replay the tour): the coach over the Important split, the recap,
        // then Get Me To Zero.
        .modifier(OnboardingTourDriver(
            onboarding: onboarding, tutorial: tutorial, composeIsPresented: compose.isPresented,
            openMessageID: { if case let .reader(id, _) = mailbox.mailboxNavigation.route { id } else { nil } }(),
            paletteOpen: commandSurfaces.isPresented || commandCenter.isPresented, sync: syncTour
        ))
        // Single keys act in this window while it is key and nobody is typing (`MailKeyMonitor`).
        .background(WindowAccessor { window in
            mailWindowRef.window = window
        })
        .background { unsubscribeShortcut }
        .onAppear(perform: startMailKeys)
        .onAppear {
            MailboxWindowRegistry.shared.register(
                id: mailboxWindowID, isKey: { mailWindowRef.window?.isKeyWindow == true }, markDone: markDoneAfterSend,
                offerUndoOfDiscard: { [compose] in compose.offerUndoOfWindowDiscard($0) },
                keepDictation: { [compose] in compose.keepDictation($0) }
            )
        }
        // Closing the window leaves what it did in the core, still undoable from another window.
        .onDisappear {
            onboarding?.releaseTour(window: mailboxWindowID)
            MailboxWindowRegistry.shared.unregister(id: mailboxWindowID)
            mailKeyMonitor?.stop()
        }
        // Recipient suggestions and the several-people check follow the mail: reloaded when
        // the app comes back and (debounced) when mail changes.
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            Task { await session.recipientSuggestions.refreshIfStale(maxAge: 30) }
        }
        #endif
        .onAppear {
            connectCompose()
            #if os(macOS)
            // The inline reply suggests from Contacts too; the session was made without them.
            session.recipientSuggestions.useContacts(contactDirectoryModel)
            #endif
            messageLabelActions.transitionMailboxSurface(
                to: Self.messageLabelSurfaceDestination(for: mailbox.selectedDestination)
            )
        }
        .onDisappear {
            messageLabelActions.transitionMailboxSurface(to: nil)
        }
        .onReceive(NotificationCenter.default.publisher(for: .plainpostAppCommand)) { notification in
            handleAppCommand(notification.plainpostAppCommand)
        }
        #if os(macOS)
        .onReceive(NotificationCenter.default.publisher(for: ComposeCommandRouting.focusDidChange)) { _ in
            refreshHintComposeFocus()
            tutorial.composeFocusChanged()
        }
        .onReceive(NotificationCenter.default.publisher(for: NSWindow.didBecomeKeyNotification)) { notification in
            refreshHintComposeFocus()
            if let window = notification.object as? NSWindow, window === mailWindowRef.window { focusListIfSettled() }
        }
        .onReceive(NotificationCenter.default.publisher(for: NSWindow.didResignKeyNotification)) { _ in
            refreshHintComposeFocus()
        }
        #endif
        .modifier(
            PlainpostNotificationRootModifier(
                request: notificationOpenRequest,
                selectedMessageID: mailbox.selectedMessageID,
                destination: mailbox.selectedDestination,
                route: mailbox.mailboxNavigation.route,
                appear: publishNotificationAttentionContext,
                disappear: {
                    PlainpostNotificationAttentionUpdate.remove(
                        sourceID: notificationAttentionSourceID
                    ).post()
                },
                open: handleNotificationOpenRequest,
                attentionChanged: publishNotificationAttentionContext
            )
        )
        // A mailto link opened with Plainpost as the default mail app: a new draft.
        .modifier(MailtoRequestHandler(requests: mailtoRequests) { presentCompose(.mailto($0)) })
        #if os(macOS)
        // Settings › Advanced asked for Agent Approvals or AI Index Status in this window.
        .modifier(MailDestinationRequestHandler(
            requests: mailDestinationRequests,
            windowNumber: { mailWindowRef.window?.windowNumber },
            show: { mailbox.setDestination($0) }
        ))
        .notificationPermission(notificationPermission)
        // The last account removed: the Add your email page comes back.
        .onChange(of: inboxSnapshot.model.setupState) { _, _ in onboarding?.accountsMayHaveChanged() }
        #endif
        .onChange(of: accountSetup.status) { _, status in
            if case .connected = status {
                invalidateInboxSnapshotHandler()
                Task {
                    await inboxSnapshot.refresh(selectedMessageID: mailbox.selectedMessageID)
                }
                #if os(iOS)
                isAccountSetupRequired = false
                if mailbox.selectedDestination == .settings && selectedSettingsDestination == .section(.accounts) {
                    mailbox.setDestination(.smartInbox)
                }
                #endif
                refreshSmartInboxActivity()
                if Self.shouldRefreshSmartInboxAfterAccountConnection(
                    isRerunActive: isSmartInboxRerunActive,
                    aiGenerationAvailable: aiGenerationAvailable()
                ) {
                    Task {
                        await refreshSmartInbox(
                            using: aiProviderSettings.selectedProviderID,
                            mode: .incremental
                        )
                    }
                }
            }
        }
        .modifier(ObservedEventReader(model: mailSearch, event: \.accessibilityAnnouncement) {
            announceMailSearchScopeChange(mailSearch.accessibilityAnnouncement)
        })
        .modifier(ObservedEventReader(model: messageLabelActions, event: \.errorEvent?.id) {
            guard let event = messageLabelActions.errorEvent else { return }
            messageOpenDiagnostic = event.message
            messageLabelActions.consumeError(id: event.id)
        })
        // Another split tab is another list: it starts at its top, and its first row has the keys.
        .onChange(of: mailbox.selectedSplitID) { _, _ in
            mailbox.recordNavigationIntent()
        }
        #if os(macOS)
        .onAppear {
            guard MailPerfProbe.isEnabled else { return }
            MailPerfProbe.selectNextSplit = {
                guard mailbox.showsSplitTabs else { return }
                selectSplit(splitsModel.tab(after: mailbox.selectedSplitID, offset: 1))
            }
            MailPerfProbe.installBenchmarks()
        }
        #endif
        // By authority, not account: a new one for the same account has its own creates. This also
        // resumes what was on its way when the app last quit.
        .task(id: calendarAuthorityIdentity) {
            currentCalendarAuthority = calendarAuthority
            connectCalendarCreates()
            await probeCalendarAvailability()
        }
        // A calendar connected or removed in Settings counts from coming back.
        .task(id: mailbox.selectedDestination.workAreaKind == .settings) {
            if mailbox.selectedDestination.workAreaKind != .settings, currentCalendarAuthority != nil { await probeCalendarAvailability() }
        }
        #if os(macOS)
        .sheet(item: $calendarAccessSheet) { route in
            if let copy = CalendarAccessCopy(route: route, host: settingsHost, authority: currentCalendarAuthority) {
                CalendarAccessSheet(copy: copy) { action in
                    calendarAccessSheet = nil
                    performCalendarAccess(action)
                }
            }
        }
        #endif
        .alert(
            "Unable to update message",
            isPresented: Binding(
                get: { messageOpenDiagnostic != nil },
                set: {
                    if !$0 {
                        messageOpenDiagnostic = nil
                        attachmentState.clear()
                        attachmentArtifact = nil
                    }
                }
            )
        ) {
            Button("OK") { dismissMessageOpenDiagnostic() }
        } message: {
            Text(messageOpenDiagnostic ?? "")
        }
        .sheet(item: $blockSender.sheet) { model in
            BlockSenderSheet(controller: blockSender, model: model)
        }
        .modifier(SnoozePresenting(model: session.snoozedMail))
        .modifier(NeedsPlainpostSyncPresenting(model: session.needsPlainpostSync))
        .plainpostSyncTurnOn(settingsHost.plainpostSync)
        .alert("Blocking", isPresented: Binding(
            get: { blockSender.failure != nil },
            set: { if !$0 { blockSender.failure = nil } }
        )) {
            Button("OK", role: .cancel) { blockSender.failure = nil }
        } message: {
            Text(blockSender.failure ?? "")
        }
        .modifier(MuteFailureAlert(mute: mute))
        .modifier(UnsubscribePresenting(controller: unsubscribe))
        // A saved attachment opens in Quick Look, from the reader or the Mac's Contact pane.
        .quickLookPreview(Binding(
            get: { attachmentArtifact?.url },
            set: { presentedURL in
                if presentedURL == nil {
                    attachmentState.clear()
                    attachmentArtifact = nil
                }
            }
        ))
        .onChange(of: approvalQueue.pendingItemCount) { _, _ in
            // `activity` refreshes the snapshot; the selection follows the queue here.
            let filteredItems = approvalQueue.items.filter { selectedApprovalFilter.matches($0) }
            if !filteredItems.contains(where: { $0.id == selectedApprovalRequestID }) {
                selectedApprovalRequestID = filteredItems.first?.id
            }
        }
        .onChange(of: mailbox.selectedDestination) { previousDestination, destination in
            // Settings, opened from the Needs Plainpost Sync sheet, closed: resume or drop.
            if previousDestination == .settings, destination != .settings { session.needsPlainpostSync.flowDidClose() }
            #if os(macOS)
            savedDraftsFilter.destinationChanged(to: destination)
            // Once the new list has appeared, its first row has the keys.
            Task { @MainActor in focusListIfSettled() }
            #endif
            if previousDestination.workAreaKind == .calendar { calendarReturn = nil }
            else if destination.workAreaKind != .calendar { invitationScrollMessageID = nil }
            commandSurfaces.invalidateMailboxSource()
            mailbox.recordNavigationIntent()
            let currentSettingsSection: PlainpostSettingsSection? =
                if case .section(let section) = selectedSettingsDestination { section } else { nil }
            let resolved = PlainpostRootDestinationTransition.resolve(
                selectedDestination: destination,
                currentSettingsSection: currentSettingsSection ?? .accounts
            )
            #if os(iOS)
            let transition = isAccountSetupRequired && destination != .settings ? .accountSetup : resolved
            #else
            let transition = resolved
            #endif
            messageLabelActions.transitionMailboxSurface(
                to: Self.messageLabelSurfaceDestination(for: transition.destination)
            )
            if transition.destination != destination {
                mailbox.selectedDestination = transition.destination
                return
            }
            if transition.dismissesSearch {
                searchController.isPresented = false
            }
            guard transition.destination.workAreaKind == .mailbox else {
                if !mailbox.mailboxNavigation.leave(for: transition.destination) { mailbox.selectedMessageID = nil }
                return
            }
            let preservedContext = previousDestination.workAreaKind == .calendar
                ? mailbox.mailboxNavigation.calendarReturnContext(destination: transition.destination)
                : nil
            let context = preservedContext ?? mailbox.listContext(destination: transition.destination)
            if !mailbox.readerRouteMatches(context) {
                mailbox.showList(context)
            }
        }
        .modifier(
            ScopedLabelSourceInvalidationModifier(
                contentRevision: viewModel.contentRevision,
                availableMessageIDs: availableMessageIDs,
                invalidate: commandSurfaces.invalidateMailboxSource
            )
        )
        #if os(iOS)
        .task {
            // iPad only now: the old compact column is re-asserted after route changes.
            reassertCompactMailboxDetailOnRouteChange()
        }
        #endif
        .modifier(MailSessionLifecycle(session: session, hooks: lifecycleHooks))
        // The store's change signal and the refresh bus, observed by this modifier and not the window. An open
        // folder (or Starred, or Done) loads when chosen and again on every mailbox change; the Mac and iPad read
        // folders from the store, already current when the refresh bus moves.
        .modifier(MailRefreshObservers(
            storeChanges: storeChangeMonitor, refreshBus: refreshBus,
            rowsSource: mailbox.selectedRowsSource, accountInboxSplit: mailbox.accountInboxSplit,
            mailboxChanged: {
                // `activity` bumps the refresh bus.
                messageLabelActions.invalidate()
                #if os(macOS)
                session.recipientSuggestions.scheduleRefresh()
                #endif
            },
            refreshed: {
                #if os(macOS)
                session.recipientSuggestions.scheduleRefresh()
                #endif
            },
            reloadStarredCount: { await session.starredCount.reload { try await session.loadStarredCount(nil) } },
            loadRows: loadSelectedRows
        ))
        .onAppear {
            // A committed action applies to the folder's rows before its overlay clears, so a
            // row never flashes back while the folder reloads.
            session.actions.didCommit = { [weak folderRows] messageID, action in
                folderRows?.applyCommitted(messageID, action)
            }
        }
        #if os(macOS)
        // The split tabs count the drawer's account scope.
        .onChange(of: currentAccountScope.accountID, initial: true) { _, accountID in
            session.splitAccountScope = accountID
        }
        // A new message sends from the account whose mail this window shows, as on the iPhone; the window at the
        // front is the one a new message's window is opened from.
        .onChange(of: composeContextAccount, initial: true) { _, account in session.reportComposeContext(account) }
        .onChange(of: appearsActive) { _, active in if active { session.reportComposeContext(composeContextAccount) } }
        #endif
        .onChange(of: mailbox.selectedRowsSource) { _, _ in
            publishNotificationAttentionContext()
            #if os(macOS)
            // Another folder, Starred or Done: once its list has appeared, its first row has the keys.
            Task { @MainActor in focusListIfSettled() }
            #endif
        }
        // The conversation chat follows the selection. The old pane's model still prepares the
        // reader's summary, though no host shows it.
        .onChange(of: conversationAIContext(viewModel: viewModel), initial: true) { _, context in
            session.conversationAI.setConversation(context)
            // Another conversation mid-turn stops the turn: its confirmation can't run here.
            session.conversationChat.follow(context.map(AgentChatModel.scope(for:)))
        }
        // Ask Mail is one chat that sees what is on screen: the open conversation, or with
        // none open the mail list as it shows, with its category and rows.
        .onChange(of: agentScreenContext(viewModel: viewModel), initial: true) { _, context in
            // While a change waits for review the list shows its messages, not the chat's scope.
            guard Self.followsAgentScreenContext(isReviewing: session.agentChat.reviewInList != nil) else { return }
            session.agentChat.followSelection(context)
        }
        // Over Calendar, Ask asks about the week (`AskMailContextCopy`), with no conversation chip.
        .onChange(of: mailbox.selectedDestination.workAreaKind == .calendar, initial: true) { _, isCalendar in
            session.agentChat.isBesideCalendar = isCalendar
        }
        #if os(macOS)
        .modifier(AskMailReviewObservers(
            chat: session.agentChat,
            destination: mailbox.selectedDestination,
            rowsSource: mailbox.selectedRowsSource,
            storeChanges: storeChangeMonitor,
            reviewChanged: { reviewing in askMailReviewChanged(reviewing, viewModel: viewModel) },
            shownChanged: {
                guard Self.followsAgentScreenContext(isReviewing: session.agentChat.reviewInList != nil) else { return }
                session.agentChat.followSelection(agentScreenContext(viewModel: viewModel))
            },
            navigated: cancelAskMailReviewOnNavigation,
            mailChanged: {
                guard session.agentChat.review != nil else { return }
                Task { await session.agentChat.refreshReview() }
            }
        ))
        #endif
        .onChange(of: conversationAIPopoverState.isPresented) { _, presented in
            guard !presented else { return }
            // Closing the chat cancels its pending confirmations.
            session.conversationChat.stop()
            session.stopRoutingAgentDrafts(from: Self.conversationAIPopoverRouteID)
            guard let request = pendingConversationAICompose else { return }
            pendingConversationAICompose = nil
            presentCompose(request)
        }
        .onChange(of: isAIInspectorPresented && inspectorSlot == .conversationAI) { _, shows in
            // Closing the inspector, or showing Ask Mail in its place, cancels the conversation
            // chat's pending confirmations.
            if !shows { session.conversationChat.stop() }
        }
        .onChange(of: isAIInspectorPresented && inspectorSlot == .askMail && showsAskSlot) { _, shows in
            // The same for Ask Mail: closed, or the conversation chat shown in its place.
            if !shows { session.agentChat.stop() }
        }
        #if os(iOS)
        .inspector(isPresented: $isAIInspectorPresented) {
            aiPanelContent(viewModel: viewModel)
                .mailInspectorColumnWidth()
        }
        #endif
        .environment(\.inlineImageParts, InlineImagePartsLoader(session))
        .environment(\.messageBodyLoader, MessageBodyLoader(session))
        .environment(\.attachmentPreviewLoader, AttachmentPreviewLoader(load: session.loadAttachmentPreview))
        .environment(\.attachmentOpenState, session.attachmentState)
    }

    /// Ask Mail, or the conversation chat, as the AI panel shows it: the Mac's own side panel
    /// beside the mail, the inspector on iPad.
    @ViewBuilder
    private func aiPanelContent(viewModel: InboxViewModel) -> some View {
        Group {
            switch shownInspectorSlot {
            case .askMail:
                #if os(macOS)
                let presentation = rightPanelPresentation
                // The Contact pane's mail loads in here, so a load that lands re-runs the panel, not the window.
                ContactActivityLoader(
                    key: contactActivityKey(viewModel: viewModel), store: contactActivity, refreshBus: refreshBus,
                    load: { [session] key in (try? await session.loadContactActivity(key.address, key.accountID)) ?? .empty }
                ) { loaded in
                    MailRightPanel(
                        slot: $rightPanelSlot,
                        offersContact: hasContactInFocus,
                        shownSlot: presentation.slot,
                        selectSlot: { item in
                            // The tabs belong to this panel: a tab opened by hand keeps it here.
                            inspectorSlot = .askMail
                            rightPanelState = MailRightPanelModel.selecting(
                                item, state: rightPanelState, contextColumnFits: mailContextColumnFits
                            )
                        },
                        contact: contactPane(viewModel: viewModel, loaded: loaded),
                        contactActions: contactPaneActions(viewModel: viewModel),
                        chat: session.agentChat,
                        close: { rightPanelState = MailRightPanelModel.closing(rightPanelState, shown: presentation.slot) }
                    ) { askMailChat(showsHeader: false) }
                }
                .background(FocusWithinProbe { hintAskPanelFocused = $0 })
                .task(id: contextMessageID) { readSelectedRowSender(contextMessageID, viewModel: viewModel) }
                #else
                askMailChat(showsHeader: true)
                #endif
            case .conversationAI:
                // Drafts open Compose beside the open message: the panel stays.
                AgentChatView(model: session.conversationChat, close: { isAIInspectorPresented = false })
                    .onAppear {
                        session.attachAgentChat()
                        session.conversationChat.openSettings = openAISettingsInWindow
                    }
            }
        }
    }

    /// Ask Mail's chat; in the Mac's right panel the panel's header stands in for its own.
    private func askMailChat(showsHeader: Bool) -> some View {
        AgentChatView(model: session.agentChat, close: { isAIInspectorPresented = false }, showsHeader: showsHeader)
            .onAppear {
                session.attachAgentChat()
                session.agentChat.openSettings = openAISettingsInWindow
            }
    }

    /// The pane the AI panel shows: the reader's context column is the Mac's right panel
    /// whatever pane was last opened by hand.
    private var shownInspectorSlot: MailInspectorSlot {
        #if os(macOS)
        rightPanelPresentation.isContextColumn ? .askMail : inspectorSlot
        #else
        inspectorSlot
        #endif
    }

    #if os(macOS)
    /// Whether a sender can fill the Contact slot: a message open or selected in Mail, the
    /// mail list (its empty state until a row is selected), or search's results (the selected
    /// result's sender). In Calendar, Settings and the rest the panel is only Ask Mail.
    private var hasContactInFocus: Bool {
        mailbox.selectedDestination.workAreaKind == .mailbox
            && (!searchController.isPresented || searchWindow.showsResults)
    }

    /// The slot the panel shows: the chosen one, Ask with no contact in focus, Contact as the
    /// reader's context column.
    private var shownRightPanelSlot: MailRightPanelSlot {
        rightPanelPresentation.slot
    }

    /// The right panel's kept state: opened by hand and on which slot, and the context column's
    /// preference.
    private var rightPanelState: MailRightPanelState {
        get {
            MailRightPanelState(
                isOpen: isAIInspectorPresented, slot: rightPanelSlot, prefersContextColumn: prefersMailContextColumn
            )
        }
        nonmutating set {
            isAIInspectorPresented = newValue.isOpen
            rightPanelSlot = newValue.slot
            prefersMailContextColumn = newValue.prefersContextColumn
        }
    }

    /// What the right panel shows now: what was opened by hand, else the context column.
    private var rightPanelPresentation: MailRightPanelPresentation {
        MailRightPanelModel.presentation(
            rightPanelState, hasContact: hasContactInFocus,
            contextColumn: prefersMailContextColumn && mailContextColumnFits
        )
    }

    /// The mail list, a conversation, or search's results show in the mail work area (search's
    /// tips and empty states keep the whole width).
    private var mailWorkAreaShown: Bool {
        mailbox.selectedDestination.workAreaKind == .mailbox
            && (!searchController.isPresented || searchWindow.showsResults)
    }

    /// The mail's context column fits: the list or a conversation shows and the work area,
    /// measured with only a panel opened by hand, is wide enough.
    private var mailContextColumnFits: Bool {
        let handOpenedWidth = isAIInspectorPresented ? AskMailPanelLayout.clamped(CGFloat(askMailPanelWidth)) : nil
        let layout = MailShellLayout.resolve(
            windowWidth: shellWindowWidth, drawerPinned: drawerPinned, rightPanelWidth: handOpenedWidth
        )
        // Less the rail's (and drawer's) column and the 1 pt line after it, and the floating
        // drawer's push while it is open.
        let workArea = MailContextColumn.workAreaWidth(
            windowWidth: shellWindowWidth, sidebarWidth: layout.sidebarWidth,
            floatingDrawerOpen: isDrawerOverlayPresented && !layout.showsPinnedDrawer
        )
        return MailContextColumn.fits(mailShown: mailWorkAreaShown, workAreaWidth: workArea)
    }
    #endif

    /// Whether Ask Mail's chat is what the panel shows, rather than the Contact slot.
    private var showsAskSlot: Bool {
        #if os(macOS)
        shownRightPanelSlot == .ask
        #else
        true
        #endif
    }

    private func dismissMessageOpenDiagnostic() {
        messageOpenDiagnostic = nil
        attachmentState.clear()
        attachmentArtifact = nil
    }

    private func handleNotificationOpen(
        _ destination: PlainpostNotificationOpenDestination
    ) {
        searchController.isPresented = false
        switch destination {
        case .message(let messageID):
            let context = MailboxListContext.mailbox(destination: .allInboxes)
            openMailboxMessage(
                messageID,
                destination: .allInboxes,
                from: context
            )
        case .accountInbox(let accountID):
            mailbox.setDestination(.allInboxes)
            notificationAccountInboxScope = notificationInboxScope(accountID)
            mailbox.recordNavigationIntent()
            mailbox.showList(
                .mailbox(destination: .allInboxes)
            )
        case .allInboxes, .messageUnavailable, .syncNodeUnreachable:
            mailbox.setDestination(.allInboxes)
            mailbox.recordNavigationIntent()
            mailbox.showList(
                .mailbox(destination: .allInboxes)
            )
        case .followUp(let messageID):
            // As a Reminders row opens it: the sent message, with Reminders to go back to.
            mailbox.setDestination(.reminders)
            mailbox.recordNavigationIntent()
            if let messageID { session.openFromReminders(MessageID(messageID)) }
        case .draft(let accountID, let draftID):
            // Only the Mac's service posts these alerts; the iPhone shell has no drawer.
            #if os(macOS)
            selectDrawerItem(.notSent)
            #else
            mailbox.setDestination(.drafts)
            #endif
            if let draft = session.localDrafts.load(AccountID(accountID)).first(where: { $0.id.rawValue == draftID }) {
                presentCompose(.restore(session.localDrafts.snapshot(draft)))
            }
        }
    }

    private func handleNotificationOpenRequest(
        _ request: PlainpostNotificationOpenRequest
    ) {
        handleNotificationOpen(request.destination)
        notificationOpenHandled(request.id)
    }

    /// Search looks in the drawer's account (Mac), else the open folder's, else every account.
    private var searchAccountScope: [AccountID] {
        #if os(macOS)
        if let accountID = currentAccountScope.accountID { return [accountID] }
        #endif
        return mailbox.selectedFolder.map { [$0.accountID] } ?? []
    }

    /// The account inboxes the user can see right now, whose new mail needs no banner: every
    /// account's in the All Inboxes list, one account's when a notification scoped the list or
    /// its Inbox folder is open, none in any other folder or view.
    static func visibleAccountInboxTokens(
        destination: PlainpostDestination,
        route: MailboxWorkspaceRoute,
        scopeAccountID: String?,
        folder: MailFolderRef?,
        allTokens: Set<String>,
        token: (String) -> String
    ) -> Set<String> {
        guard destination == .allInboxes, case .list = route else { return [] }
        if let folder {
            return folder.role == .inbox ? [token(folder.accountID.rawValue)] : []
        }
        if let scopeAccountID { return [token(scopeAccountID)] }
        return allTokens
    }

    private func publishNotificationAttentionContext() {
        let visibleMessageToken: String?
        if case .reader(let messageID, _) = mailbox.mailboxNavigation.route {
            visibleMessageToken = notificationMessageToken(messageID)
        } else {
            visibleMessageToken = nil
        }
        // Starred and Done aren't inboxes: their new mail still needs a banner.
        let visibleAccountTokens = mailbox.showsStarred || mailbox.showsDone || mailbox.showsMuted || mailbox.shownLabelID != nil ? [] : Self.visibleAccountInboxTokens(
            destination: mailbox.selectedDestination,
            route: mailbox.mailboxNavigation.route,
            scopeAccountID: notificationAccountInboxScope?.accountID,
            folder: mailbox.selectedFolder,
            allTokens: notificationAccountInboxTokens,
            token: NotificationOpaqueIdentities.accountInboxToken(for:)
        )
        PlainpostNotificationAttentionUpdate.set(
            sourceID: notificationAttentionSourceID,
            context: PlainpostNotificationAttentionContext(
                visibleMessageToken: visibleMessageToken,
                visibleAccountInboxTokens: visibleAccountTokens
            )
        ).post()
    }

    @ViewBuilder
    private func mailboxSplitView(viewModel: InboxViewModel) -> some View {
        switch PlainpostRootWorkspacePresentation.resolve(
            for: mailbox.selectedDestination.workAreaKind
        ) {
        case .sidebarAndWorkspace:
            #if os(iOS)
            NavigationSplitView(preferredCompactColumn: $compactMailboxColumn) {
                mailboxSidebar(viewModel: viewModel)
            } detail: {
                mailboxWorkspace(viewModel: viewModel)
            }
            .navigationSplitViewStyle(.balanced)
            #else
            // A plain stack, not a split view: NavigationSplitView keeps its sidebar at least
            // 140pt and lays the detail out from that, so a 52pt rail left an 88pt gap.
            HStack(spacing: 0) {
                // The rail on the chrome level (the pinned drawer on the raised level), under the
                // title bar band, then its edge to the work area (`MailShellSidebar`).
                shellSidebar(viewModel: viewModel, drawsChrome: true)
                workspaceOrSearch(viewModel: viewModel)
                    .askMailSidePanel(isPresented: rightPanelPresentation.isPresented) { aiPanelContent(viewModel: viewModel) }
                    // The drawer pushes the list: its rows run on to the window's edge.
                    .environment(\.mailboxRowsUncapped, drawerOverlayPresentation.wrappedValue)
                    .safeAreaInset(edge: .bottom, spacing: 0) { hintStripInset }
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
            // The floating drawer is a sheet over the window's leading edge, the rail included
            // (one nav column at a time); the mail narrows beside it, whole, not covered or clipped.
            .mailDrawerOverlay(isPresented: drawerOverlayPresentation, pushes: true,
                               scrimBottomClearance: toastHintStripClearance) { shellDrawer(viewModel: viewModel) }
            // The window takes its title from here, since the reader's own title doesn't reach
            // it: the Window menu and Mission Control name the open conversation, else the mailbox.
            .navigationTitle(macMailWindowTitle(viewModel: viewModel))
            .modifier(shellTracking)
            .modifier(accountScopeTracking)
            .focusedSceneValue(\.mailShellMenuState, shellMenuState)
            #endif
        case .sidebarContentAndDetail:
            #if os(macOS)
            NavigationSplitView {
                shellSidebar(viewModel: viewModel)
                    .navigationTitle("Plainpost")
            } content: {
                primaryColumn(viewModel: viewModel)
                    .mailDrawerOverlay(isPresented: drawerOverlayPresentation) { shellDrawer(viewModel: viewModel) }
            } detail: {
                detailColumn(viewModel: viewModel)
                    .askMailSidePanel(isPresented: rightPanelPresentation.isPresented) { aiPanelContent(viewModel: viewModel) }
                    .safeAreaInset(edge: .bottom, spacing: 0) { hintStripInset }
            }
            .navigationSplitViewStyle(.balanced)
            .modifier(shellTracking)
            .modifier(accountScopeTracking)
            .focusedSceneValue(\.mailShellMenuState, shellMenuState)
            #else
            NavigationSplitView {
                mailboxSidebar(viewModel: viewModel)
            } content: {
                primaryColumn(viewModel: viewModel)
            } detail: {
                detailColumn(viewModel: viewModel)
            }
            .navigationSplitViewStyle(.balanced)
            #endif
        }
    }

    /// Ask Mail's list shows in the mail list: what it opens or acts on is the message it names.
    private var showsAskMailList: Bool {
        session.agentChat.reviewInList != nil || session.agentChat.shownList != nil
    }

    private var listActionScope: MailActionScope {
        .ofList(showsOneFolder: mailbox.selectedFolder != nil, showsAskMailList: showsAskMailList)
    }

    private var readerActionScope: MailActionScope { .ofReader(showsAskMailList: showsAskMailList) }

    /// How far a removal of `messageID` reaches: the whole conversation while it is the one the
    /// reader shows, else as the list's rows do.
    private func actionScope(of messageID: String) -> MailActionScope {
        if case let .reader(openMessageID, _) = mailbox.mailboxNavigation.route, openMessageID == messageID {
            return readerActionScope
        }
        return listActionScope
    }

    /// The rows' Not done and Unmute: the Mac's; the iPad offers neither from a list row.
    private var rowNotDoneHandler: (@MainActor (String) -> (@MainActor () -> Void)?)? {
        #if os(macOS)
        notDoneHandler
        #else
        nil
        #endif
    }

    private var rowUnmuteHandler: (@MainActor (String) -> (@MainActor () -> Void)?)? {
        #if os(macOS)
        unmuteHandler
        #else
        nil
        #endif
    }

    #if os(macOS)
    /// Compose hints show only while a composer has the keyboard and this is the key window.
    private func refreshHintComposeFocus() {
        hintComposeFocused = ComposeCommandRouting.isComposeFocused && mailWindowRef.window?.isKeyWindow == true
    }

    // MARK: Single keys, Done and Undo

    /// Installs this window's single keys. The monitor acts only while this window is key
    /// (`MailKeyMonitor.handle` compares the key window with this one).
    private func startMailKeys() {
        if mailKeyMonitor == nil {
            mailKeyMonitor = MailKeyMonitor(
                window: { mailWindowRef.window },
                focus: { mailKeyFocus },
                isSendPending: { isUndoSendPending },
                paletteOpen: {
                    MailKeyGuards.overlayOpen(
                        commandCenter: commandCenter.isPresented, commandSurfaces: commandSurfaces.isPresented,
                        movePalette: movePalette != nil, shortcutList: isShortcutListPresented,
                        floatingDrawer: drawerOverlayPresentation.wrappedValue,
                        calendarForm: calendarCreates?.form != nil
                    ) || session.snoozedMail?.requestedTargets.isEmpty == false || session.scheduledMail?.requestedFollowUp != nil
                },
                // While the tour runs Esc in the list is a command, so it can end the tour.
                hasSelection: { !mailbox.selection.isEmpty || tutorial.isActive },
                showsSplitTabs: { mailbox.showsSplitTabs },
                // Reminders and Scheduled: where a Z has no mail action to find first.
                canUndoReminder: {
                    mailbox.selectedDestination.workAreaKind == .scheduledMail && session.snoozedMail?.newestBatch != nil
                },
                perform: performMailKey
            )
        }
        mailKeyMonitor?.start()
        session.startReminderRefresh()
        if let plainpostSync = settingsHost.plainpostSync { session.connectHostedSync(plainpostSync) }
        commandCenter.contextProvider = { commandContext }
        session.openSettingsDestination = { destination in
            showSettings(destination)
            #if !os(macOS)
            // Asked from a compose window, this window may be behind it.
            mailWindowRef.window?.makeKeyAndOrderFront(nil)
            #endif
        }
        connectMute()
        connectUnsubscribe()
    }

    /// What ⌘K can act on: the selection in the list, else the open conversation, with the
    /// accounts to switch to.
    private var commandContext: CommandContext {
        // As the keys: the selection, else the focused row in the list; the open conversation in the reader.
        let ordered = mailbox.scrollRuntime.orderedMessageIDs
        var ids: [String] = []
        if mailKeyFocus == .list {
            ids = mailbox.selection.ordered(in: ordered)
            if ids.isEmpty, let focused = mailbox.selectedMessageID, ordered.contains(focused) { ids = [focused] }
        }
        let target = ids.isEmpty ? keyMessageID.map { [$0] } ?? [] : ids
        let byID = selectedRows(target)
        var context = CommandContext(
            hasConversation: mailKeyFocus == .reader && !target.isEmpty,
            selectionCount: ids.count,
            accounts: session.directory.sections.map { CommandAccount(scope: .account($0.id), name: $0.title) },
            smartInboxEnabled: aiProviderSettings.smartInboxEnabled,
            canUndo: messageActions.ledger.canUndo
        )
        if target.count == 1 {
            context.mute = muteState(forMessageID: target[0])
            context.offersUnsubscribe = unsubscribeSender(forMessageID: target[0]) != nil
        }
        context.showsSplits = usesSplits
        context.offersGetMeToZero = session.selectInboxOlderThan != nil
        context.hasWritableCalendar = calendarAccess == .ready
        context.aiAvailable = !AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore())
        context.labels = drawerAutoLabels
            .filter { label in currentAccountScope.accountID.map(label.scope.includes) ?? true }
            .map { CommandLabel(id: $0.id, title: $0.title) }
        if usesSplits {
            context.splitTabs = splitsModel.tabs
            if target.count == 1, let sender = splitSender(forMessageID: target[0]) {
                context.focusedSender = sender
                context.senderOverride = splitsModel.override(for: sender)
            }
        }
        return context
    }

    /// The one conversation ⌘K acts on, as `commandContext` picks it; nil for none or several.
    private var commandTargetMessageID: String? {
        let ordered = mailbox.scrollRuntime.orderedMessageIDs
        return MailKeyDispatch.singleConversation(
            focus: mailKeyFocus, selection: mailbox.selection.ordered(in: ordered),
            selectedMessageID: mailbox.selectedMessageID, orderedIDs: ordered, keyMessageID: keyMessageID
        )
    }

    // MARK: New events from the mail

    private var calendarAccess: CalendarAccessRoute {
        calendarProbe.route(authority: currentCalendarAuthority, isMember: deviceAccount?.isNodeAccount ?? false)
    }

    /// B, ⌘K and "…": the form over the mail with the conversation's people and subject, or what
    /// is in the way. Calendars not known to be there are read first.
    private func beginEventFromConversation(_ messageID: String) {
        Task {
            if calendarAccess == .connecting, let deviceAccount {
                await deviceAccount.prepareCalendarAuthority()
                adoptCalendarAuthority(deviceAccount.calendarAuthority)
            }
            if calendarAccess != .ready { await probeCalendarAvailability() }
            guard calendarAccess == .ready, let calendarCreates else {
                calendarAccessRetry = messageID
                calendarAccessSheet = calendarAccess
                return
            }
            let start = session.conversationEventStart(messageID: messageID)
            calendarCreates.begin(draft: start.draft, connections: calendarProbe.connections ?? [], owner: ObjectIdentifier(calendarCommands), guestNames: start.guestNames)
        }
    }

    /// ⌘K's New Event: Calendar, with the form at the next half hour.
    private func beginNewEventInCalendar() {
        selectRailItem(.calendar)
        if let week = calendarCommands.model {
            week.beginCreateAtNextHalfHour()
        } else if let calendarCreates {
            let slot = CalendarSlot.nextHalfHour(after: calendarClock(), calendar: .current)
            calendarCreates.begin(draft: .slot(slot, timezoneID: TimeZone.current.identifier), connections: calendarProbe.connections ?? [], owner: ObjectIdentifier(calendarCommands))
        }
    }

    private func openCalendarSettings() {
        showSettings(.section(.calendars))
    }

    private func performCalendarAccess(_ action: CalendarAccessCopy.Action) {
        CalendarAccessCopy.perform(action, host: settingsHost, openSettings: openSettingsSection) {
            if let calendarAccessRetry { beginEventFromConversation(calendarAccessRetry) }
        }
    }

    /// The Calendar page's buttons: Retry reads the calendar's state again.
    private func performCalendarPageAccess(_ action: CalendarAccessCopy.Action) {
        CalendarAccessCopy.perform(action, host: settingsHost, openSettings: openSettingsSection) {
            Task {
                await deviceAccount?.prepareCalendarAuthority()
                adoptCalendarAuthority(deviceAccount?.calendarAuthority)
                await probeCalendarAvailability()
            }
        }
    }

    private func openSettingsSection(_ section: PlainpostSettingsSection) {
        showSettings(.section(section))
    }

    /// Calendar shows its own notice; over the mail, the form's calendars turning out to be gone
    /// is the same sheet as finding that out first.
    private func showCalendarNotice(_ notice: String?) {
        guard notice != nil, mailbox.selectedDestination.workAreaKind != .calendar else { return }
        calendarCreates?.dismissNotice()
        calendarAccessSheet = .connectCalendar
    }

    // MARK: Unsubscribe

    /// The sender Unsubscribe is offered for in `messageID`'s conversation: the message has a
    /// usable List-Unsubscribe link and its sender (never one of the user's own addresses)
    /// isn't remembered as unsubscribed. Nil when it isn't offered.
    private func unsubscribeSender(forMessageID messageID: String) -> String? {
        guard session.allowsMailboxMutations(),
              let sender = session.muteSenderAddress(forMessageID: messageID),
              unsubscribe.offers(messageID: messageID, sender: sender) else { return nil }
        return sender
    }

    /// ⌘U, the header link, "…" › Unsubscribe and ⌘K: the confirmation sheet.
    private func beginUnsubscribe(_ messageID: String) {
        guard let sender = unsubscribeSender(forMessageID: messageID) else { return }
        connectUnsubscribe()
        unsubscribe.begin(messageID: messageID, sender: sender)
    }

    /// "Also mark their existing mail Done" is one Done batch in this window, with its toast
    /// and Undo. Connected again before each unsubscribe, so the window it was asked in does it.
    /// The messages are all Inbox mail, whatever folder this window shows.
    private func connectUnsubscribe() {
        unsubscribe.markDone = { ids in
            Task { _ = await messageActions.performBatch(.archive, messageIDs: ids, shownIn: "INBOX", conversationKeys: [:]) }
        }
    }

    /// ⌘U: Unsubscribe for the conversation the keys act on (the open one, or the list's
    /// focused row), in this window only. It does nothing while a text field has focus (the
    /// search field, a quick reply), so typing never starts an unsubscribe.
    private var unsubscribeShortcut: some View {
        let target = commandTargetMessageID.flatMap { unsubscribeSender(forMessageID: $0) != nil ? $0 : nil }
        return Button("Unsubscribe") {
            guard let target, !(NSApp.keyWindow?.firstResponder is NSText) else { return }
            beginUnsubscribe(target)
        }
        .keyboardShortcut("u", modifiers: .command)
        .disabled(target == nil)
        .opacity(0)
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }

    // MARK: Mute

    /// Mute and Mute sender for one conversation: whether it can be muted (it has a root
    /// Message-ID), and whether it, and its sender, are muted.
    private func muteState(forMessageID messageID: String) -> CommandMuteState {
        let thread = session.muteThreadTarget(forMessageID: messageID)
        let sender = session.muteSenderAddress(forMessageID: messageID)
        let rule = session.threadMuteRule(forMessageID: messageID)
        return CommandMuteState(
            canMute: thread != nil || rule != nil, isMuted: rule != nil,
            sender: sender, senderIsMuted: sender.map { mute.isMuted(.sender(address: $0)) } ?? false
        )
    }

    /// Mute marks Done and moves back to the Inbox in this window. Connected again
    /// before each mute, so the window it was asked in does it.
    private func connectMute() {
        mute.markDone = { messageID, onUndo in markDone(messageID, isMute: true, onUndo: onUndo) }
        mute.moveToInbox = { markNotDone($0) }
    }

    /// ⇧M and "…" › Mute: mutes the conversation (it is marked Done, with "Muted · Undo"), or
    /// unmutes a muted one (its rule goes, and a Done conversation goes back to the Inbox).
    /// Nothing for a conversation without a root Message-ID.
    private func toggleMute(_ messageID: String) {
        if session.threadMuteRule(forMessageID: messageID) != nil {
            unmuteConversation(messageID)
        } else if let target = session.muteThreadTarget(forMessageID: messageID) {
            connectMute()
            Task { await mute.mute(target, conversationMessageID: messageID) }
        }
    }

    /// Unmute (`MailSession.unmuteConversation`, as on the iPhone): the rule goes, and a Done
    /// conversation goes back to the Inbox in this window.
    private func unmuteConversation(_ messageID: String) {
        connectMute()
        session.unmuteConversation(messageID, shownIn: mailbox.selectedFolder?.path)
    }

    /// The context menu's Unmute for a row of the Muted view.
    /// Rows build their context menu on every render, so outside the Muted view this returns
    /// before reading the conversation from the store: that read ran once per row per scroll frame.
    private func unmuteHandler(_ messageID: String) -> (@MainActor () -> Void)? {
        guard mailbox.showsMuted, session.threadMuteRule(forMessageID: messageID) != nil else { return nil }
        return { unmuteConversation(messageID) }
    }

    /// Mute sender: their future mail skips the Inbox (it stays searchable, and in Done); their
    /// existing mail stays where it is. Unmute sender when they are muted.
    private func toggleMuteSender(_ messageID: String) {
        guard let address = session.muteSenderAddress(forMessageID: messageID) else { return }
        toggleMuteSender(address: address)
    }

    /// Mute sender for an address (the Contact pane's person), or Unmute sender.
    private func toggleMuteSender(address: String) {
        let target = MuteTarget.sender(address: address)
        connectMute()
        if let rule = mute.rule(for: target) {
            Task { await mute.unmute(ruleID: rule.id, restoreToInboxMessageID: nil) }
        } else {
            Task { await mute.mute(target, conversationMessageID: nil) }
        }
    }

    // MARK: Contact pane

    /// The message the Contact pane follows: search's selected result while search shows, else
    /// the mail's selection.
    private var contextMessageID: String? {
        #if os(macOS)
        if searchController.isPresented { return searchWindow.selectedMessageID?.rawValue }
        #endif
        return mailbox.selectedMessageID
    }

    /// The focused message's sender, for the Contact pane: the open conversation's message, else
    /// the selected list row's or search result's (`selectedRowSender`); nil with nothing selected.
    private func contactSender(viewModel: InboxViewModel) -> ContactPaneSender? {
        guard let messageID = contextMessageID else { return nil }
        if let pickedContact, pickedContact.contextMessageID == messageID { return pickedContact.person }
        if let message = viewModel.selectedThread.messages.first(where: { $0.id == messageID }) {
            return messageSender(messageID, address: message.sender, displayName: message.senderDisplayName)
        }
        if let row = viewModel.classicRows.first(where: { $0.id == messageID }) {
            return messageSender(messageID, address: row.sender, displayName: row.senderDisplayName)
        }
        return selectedRowSender?.messageID == messageID ? selectedRowSender : nil
    }

    /// A message's sender for the Contact pane; one of the user's own addresses is theirs.
    private func messageSender(_ messageID: String, address: String, displayName: String?) -> ContactPaneSender {
        ContactPaneSender(
            messageID: messageID, address: address, displayName: displayName,
            isOwn: session.menuOwnAddresses.contains(MailContact.normalizedEmail(address))
        )
    }

    /// The reader header's name, avatar or People row: that person's card in the Contact pane,
    /// which opens on Contact (as the context column where it fits).
    private func showContactPane(for person: ContactPaneSender) {
        pickedContact = (contextMessageID, person)
        inspectorSlot = .askMail
        rightPanelState = MailRightPanelModel.selecting(.contact, state: rightPanelState, contextColumnFits: mailContextColumnFits)
    }

    /// Reads the selected row's sender for the context column beside the list.
    /// A row the list shows names its sender itself (`contactSender`), so only another message (search's result) is
    /// read. With nothing selected it keeps the last one: it only shows for its own message. Each change of it was
    /// one more update of the whole window after an archive moved the focus (#47).
    private func readSelectedRowSender(_ messageID: String?, viewModel: InboxViewModel) {
        guard let messageID, selectedRowSender?.messageID != messageID,
              !viewModel.classicRows.contains(where: { $0.id == messageID }) else { return }
        selectedRowSender = session.messageSummary(messageID).map {
            messageSender(messageID, address: $0.from.rawValue, displayName: $0.fromDisplayName)
        }
    }

    /// What the Contact pane's mail is read for: the sender, in the drawer's account scope. Nil
    /// while the panel shows Ask, or with no conversation open.
    private func contactActivityKey(viewModel: InboxViewModel) -> ContactActivityKey? {
        guard rightPanelPresentation.isPresented, shownRightPanelSlot == .contact,
              let sender = contactSender(viewModel: viewModel) else { return nil }
        let accountID: AccountID? = if case .account(let id) = currentAccountScope { id } else { nil }
        return ContactActivityKey(address: MailContact.normalizedEmail(sender.address), accountID: accountID)
    }

    /// The Contact pane for the open message's sender: their card, the mail read for them
    /// (none until it is), and whether they are muted and Unsubscribe is offered.
    private func contactPane(
        viewModel: InboxViewModel, loaded: (key: ContactActivityKey, activity: ContactActivity)?
    ) -> ContactPaneModel? {
        guard let sender = contactSender(viewModel: viewModel) else { return nil }
        let card = MailContactCard.card(
            address: sender.address, displayName: sender.displayName, directory: contactDirectorySnapshot
        )
        let activity = ContactActivityLoad.shown(for: contactActivityKey(viewModel: viewModel), loaded: loaded)
        let address = card.addresses.first ?? ""
        let pinnable = usesSplits ? sender.ruleAddress : nil
        return ContactPaneModel(
            card: card, activity: activity,
            senderMuted: mute.isMuted(.sender(address: address)),
            canUnsubscribe: sender.offersUnsubscribe && unsubscribeSender(forMessageID: sender.messageID) != nil,
            senderOverride: pinnable.flatMap { splitsModel.override(for: $0) },
            splitChoices: pinnable == nil ? [] : splitsModel.pinTargets,
            // The open conversation, or the selected row's beside the list, isn't a "recent" one.
            openConversationMessageIDs: Set(viewModel.selectedThread.messages.map(\.id)).union([sender.messageID]),
            isOwn: sender.isOwn
        )
    }

    /// The Contact pane's taps: a conversation opens in the reader, an attachment in Quick
    /// Look (the reader's own save path), and the sender actions act on the person shown
    /// (Unsubscribe only for the message's own sender, none for the user's own addresses).
    private func contactPaneActions(viewModel: InboxViewModel) -> ContactPaneActions {
        var actions = ContactPaneActions()
        guard let person = contactSender(viewModel: viewModel) else { return actions }
        actions.openConversation = { openContactConversation($0) }
        actions.openAttachment = { attachment in
            Task { await openAttachment(attachment) }
        }
        if let address = person.ruleAddress {
            actions.toggleMuteSender = { toggleMuteSender(address: address) }
            if usesSplits {
                actions.setSenderSplit = { moveSender(address: address, to: $0) }
            }
        }
        if person.offersUnsubscribe {
            actions.unsubscribe = { beginUnsubscribe(person.messageID) }
        }
        switch ContactPaneModel.contactsAccessPrompt(contactDirectorySnapshot.authorization) {
        case .ask?:
            if let contactDirectoryModel {
                actions.contactsAccess = (.ask, { Task { await contactDirectoryModel.requestAccessAndRefresh() } })
            }
        case .openSettings?:
            actions.contactsAccess = (.openSettings, { NSWorkspace.shared.open(ContactPaneModel.contactsSettingsURL) })
        case nil:
            break
        }
        return actions
    }

    /// Opens one of the sender's conversations in the reader, as Ask Mail opens a message: what
    /// the row knows shows at once, the conversation once loaded. The list stays as it is.
    private func openContactConversation(_ row: MessageRowModel) {
        inboxSnapshot.showProvisionalThread(.provisional(row))
        Task { await inboxSnapshot.loadThread(messageID: row.id) }
        openListMessage(row.id, from: mailbox.currentListContext())
    }

    /// The list or the reader of the mail work area; only the G chord on the utility pages and
    /// Settings; nothing in search.
    private var mailKeyFocus: MailKeyFocus {
        guard !searchController.isPresented else { return .none }
        switch mailbox.selectedDestination.workAreaKind {
        // Settings too: G then a letter goes back to the mail, as on the other pages.
        case .aiIndexStatus, .settings: return .utility
        // The special lists whose rows the keys walk.
        case .approvalQueue: return .specialList
        case .scheduledMail: return mailbox.selectedDestination == .reminders ? .specialList : .utility
        case .calendar: return .calendar
        case .mailbox: break
        default: return .none
        }
        switch mailbox.mailboxNavigation.route {
        case .reader: return .reader
        case .list: return .list
        }
    }

    /// The conversation a key acts on: the open one in the reader, the focused row in the list
    /// while it is listed.
    private var keyMessageID: String? {
        MailKeyDispatch.keyMessageID(
            focus: mailKeyFocus, route: mailbox.mailboxNavigation.route,
            selectedMessageID: mailbox.selectedMessageID, orderedIDs: mailbox.scrollRuntime.orderedMessageIDs
        )
    }

    /// The list keeps a focused row for the keys once it has settled (`ensureListFocus`).
    private func focusListIfSettled() {
        guard !isListLoading else { return }
        mailbox.ensureListFocus(orderedIDs: mailbox.scrollRuntime.orderedMessageIDs)
    }

    /// A single key: the keyboard tour sees it first (it keeps only its Continue ↩ and Esc),
    /// then it runs and the tour hears what ran.
    private func performMailKey(_ command: MailKeyCommand) {
        if tutorial.consume(command, focus: mailKeyFocus, textInputFocused: ComposeCommandRouting.isComposeFocused) { return }
        // A key's (or ⌘K's) mail action reports surface shortcut (#75).
        messageActions.byShortcut { runMailKey(command) }
        tutorial.didPerform(command)
    }

    /// Runs a single key's command: on the selection while there is one (E, H, S, U, #, !, L,
    /// V), else on the open conversation or the focused row.
    private func runMailKey(_ command: MailKeyCommand) {
        if mailKeyFocus == .specialList, command == .next || command == .previous || command == .open {
            if mailbox.selectedDestination.workAreaKind == .approvalQueue {
                // The review beside the list follows the chosen request; ↩ has nothing more to open.
                guard command != .open else { return }
                selectedApprovalRequestID = MailboxRowKeyboardNavigation.nextID(
                    current: selectedApprovalRequestID, direction: command == .next ? .down : .up,
                    orderedIDs: approvalQueue.items(matching: selectedApprovalFilter).map(\.id)
                ) ?? selectedApprovalRequestID
            } else {
                remindersKeyRequest = RemindersKeyRequest(command: command, serial: (remindersKeyRequest?.serial ?? 0) &+ 1)
            }
            return
        }
        switch command {
        case .calendar(let key):
            calendarCommands.perform(key)
            return
        case .undo:
            // One stack, newest first: a pending send, a mail action, a label change, a sender move, a reminder
            // batch, a block or mute, a discarded draft, or another window's or Ask Mail's action.
            messageActions.ledger.undoNewest()
            return
        case .compose:
            presentCompose(.new)
            return
        case .search:
            searchController.present(query: nil, accountScope: searchAccountScope)
            return
        case .shortcutList:
            isShortcutListPresented = true
            return
        case .newEventFromConversation:
            if let messageID = commandTargetMessageID {
                beginEventFromConversation(messageID)
            } else {
                // No conversation for the key to act on.
                NSSound.beep()
            }
            return
        case .summary:
            // The open conversation's: in the list no conversation is open.
            if mailKeyFocus == .reader { openSummaryInAsk() }
            return
        case .nextSplit, .previousSplit:
            guard mailbox.showsSplitTabs else { return }
            selectSplit(splitsModel.tab(after: mailbox.selectedSplitID, offset: command == .nextSplit ? 1 : -1))
            return
        case .go(let target):
            // Through the drawer's own selection, so its highlight and the scope follow.
            let scope = currentAccountScope
            let sections = MailDrawerModel.sections(
                scope: scope, accounts: session.directory.sections, unreadCounts: SidebarUnreadCounts(rows: []),
                showsSmartInbox: aiProviderSettings.smartInboxEnabled, showsNodeMailboxes: false
            )
            if target == .labelPicker {
                openLabelPicker(scope: scope)
                return
            }
            if let item = MailKeyDispatch.drawerItem(for: target, scope: scope, sections: sections) {
                selectDrawerItem(item)
            }
            return
        case .next, .previous, .top, .bottom:
            moveByKey(command)
            return
        case .back:
            // Esc clears the list's selection first; in the reader it goes back to the list.
            pendingKeyCompose = nil
            if mailKeyFocus == .list, !mailbox.selection.isEmpty {
                mailbox.clearSelection()
                return
            }
            if mailKeyFocus == .reader { mailbox.returnToList() }
            return
        case .nextMessage, .previousMessage:
            guard mailKeyFocus == .reader else { return }
            readerMessageStep = ReaderMessageStep(
                forward: command == .nextMessage, serial: (readerMessageStep?.serial ?? 0) &+ 1
            )
            return
        case .toggleSelect:
            // X: the focused row in or out of the selection.
            guard mailKeyFocus == .list, let focused = mailbox.selectedMessageID,
                  mailbox.scrollRuntime.orderedMessageIDs.contains(focused) else { return }
            mailbox.selection.toggle(focused)
            return
        case .extendDown, .extendUp:
            extendSelectionByKey(down: command == .extendDown)
            return
        case .selectAll:
            guard mailKeyFocus == .list else { return }
            mailbox.selection.selectAll(mailbox.scrollRuntime.orderedMessageIDs)
            return
        case .done, .remind, .star, .toggleRead, .trash, .spam, .label, .move:
            // In the list they act on the selection; in the reader, on the open conversation.
            if MailSelectionRouting.actsOnSelection(inList: mailKeyFocus == .list, selectionIsEmpty: mailbox.selection.isEmpty) {
                performOnSelection(command)
                return
            }
        case .mute:
            // One conversation: the open one or the focused row; a selection only of one.
            if mailKeyFocus == .list, !mailbox.selection.isEmpty {
                let selected = mailbox.selection.ordered(in: mailbox.scrollRuntime.orderedMessageIDs)
                if selected.count == 1, !inboxMailActions.isPending(messageID: selected[0]) { toggleMute(selected[0]) }
                return
            }
        case .notDone:
            // In the list it acts on the selection, as Done does; in the reader, on the open one.
            if MailSelectionRouting.actsOnSelection(inList: mailKeyFocus == .list, selectionIsEmpty: mailbox.selection.isEmpty) {
                performOnSelection(command)
                return
            }
        case .open, .reply, .replyAll, .forward:
            break
        }
        // ↩ before any row has the focus (the list was still loading when it settled, or the
        // focused row left it): the first row takes it, as J would, and opens.
        if command == .open, mailKeyFocus == .list, keyMessageID == nil {
            mailbox.ensureListFocus(orderedIDs: mailbox.scrollRuntime.orderedMessageIDs)
        }
        guard let messageID = keyMessageID else { return }
        performConversationCommand(command, on: messageID, inReader: mailKeyFocus == .reader)
    }

    /// A key's command, or the reader header's action, on one conversation: the open one
    /// (`inReader`) or the focused row. The header's controls run the keys' own path.
    private func performConversationCommand(_ command: MailKeyCommand, on messageID: String, inReader: Bool) {
        guard !inboxMailActions.isPending(messageID: messageID) else { return }
        let row = listViewModel.rows(for: mailbox.selectedDestination).first { $0.id == messageID }
        switch command {
        case .done:
            markDone(messageID)
        case .mute:
            toggleMute(messageID)
        case .notDone:
            // Only for a conversation in Done; from Sent, Trash, Junk or a folder nothing happens.
            let offered = inReader
                ? NotDone.offersForOpenConversation(copyRoles: copyRoles(ofMessage: messageID))
                : offersNotDone(forListRow: messageID)
            if offered { markNotDone(messageID) }
        case .trash:
            messageActions.perform(
                .delete, messageID: messageID, navigateAfter: listFocusAfterRemoving(messageID), scope: actionScope(of: messageID)
            )
        case .spam:
            let spam = session.spamRowAction(forMessageID: messageID, shownIn: mailbox.selectedFolder?.path)
            if let action = spam.mailAction {
                messageActions.perform(
                    action, messageID: messageID,
                    navigateAfter: action.removesMessage ? listFocusAfterRemoving(messageID) : nil,
                    scope: actionScope(of: messageID)
                )
            }
        case .star:
            let flagged = row?.isFlagged ?? session.isMessageFlagged(messageID)
            messageActions.perform(flagged ? .unflag : .flag, messageID: messageID)
        case .toggleRead:
            // A conversation that isn't on the list (opened from search) reads its stored state.
            guard let isUnread = row?.isUnread ?? session.messageSummary(messageID).map({ !$0.isSeen }) else { return }
            messageActions.perform(isUnread ? .markRead : .markUnread, messageID: messageID)
        case .remind:
            // The header's button while a conversation is open, else the row's clock.
            session.requestRemindMe(
                [MessageID(messageID)],
                anchors: inReader ? [.conversationHeader, .row(messageID)] : [.row(messageID)]
            )
        case .label:
            if let row { commandSurfaces.openLabels(for: row) }
        case .move:
            movePalette = MovePaletteRequest(
                messageIDs: [messageID],
                folders: moveFolders(forMessageID: messageID),
                contextLine: row.map { "\($0.senderDisplayName ?? $0.sender) · \($0.subject)" }
                    // Opened from search, so not on the list: the stored message says.
                    ?? session.messageSummary(messageID).map { "\($0.fromDisplayName ?? $0.from.rawValue) · \($0.subject)" }
                    ?? ""
            )
        case .open:
            if mailKeyFocus == .list { openListRowByKey(messageID) }
        case .reply, .replyAll, .forward:
            composeByKey(command, messageID: messageID)
        default:
            break
        }
    }

    /// J/K and ⌘↑/⌘↓: in the list they move the selection; in the reader they open that
    /// conversation, which stays in the reader. A conversation not on the list has no neighbours.
    private func moveByKey(_ command: MailKeyCommand) {
        let ordered = mailbox.scrollRuntime.orderedMessageIDs
        switch mailKeyFocus {
        case .list:
            guard let target = MailKeyDispatch.adjacent(command, current: mailbox.selectedMessageID, orderedIDs: ordered)
            else { return }
            mailbox.selectedMessageID = target
            listKeyRequest = MailboxListKeyRequest(
                messageID: target, opens: false, serial: (listKeyRequest?.serial ?? 0) &+ 1
            )
        case .reader:
            openAdjacentConversation(command)
        case .none, .utility, .specialList, .calendar:
            break
        }
    }

    /// The conversation before (`.previous`) or after (`.next`) the open one in its list; nil
    /// at the list's end or with no conversation open.
    private func adjacentConversation(_ command: MailKeyCommand) -> String? {
        guard case let .reader(openMessageID, _) = mailbox.mailboxNavigation.route else { return nil }
        let ordered = mailbox.scrollRuntime.orderedMessageIDs
        guard ordered.contains(openMessageID) else { return nil }
        return MailKeyDispatch.adjacent(command, current: openMessageID, orderedIDs: ordered)
    }

    /// J and K in the reader, and the header's ↓ and ↑: opens the next or previous conversation
    /// in place of the open one.
    private func openAdjacentConversation(_ command: MailKeyCommand) {
        guard case let .reader(_, returnContext) = mailbox.mailboxNavigation.route,
              let target = adjacentConversation(command)
        else { return }
        session.openMailboxMessage(
            target, destination: mailbox.selectedDestination, from: returnContext, keepingFolder: true
        )
    }

    /// ↩ on the list: the list opens its selected row, as its own Return does. False when the
    /// row isn't on the list.
    @discardableResult
    private func openListRowByKey(_ messageID: String) -> Bool {
        guard mailbox.scrollRuntime.orderedMessageIDs.contains(messageID) else { return false }
        listKeyRequest = MailboxListKeyRequest(
            messageID: messageID, opens: true, serial: (listKeyRequest?.serial ?? 0) &+ 1
        )
        return true
    }

    /// R, F, and ↩ in the reader: the reader's Reply, Forward and Reply All. In the list the
    /// conversation opens first and the reply follows once its thread shows.
    private func composeByKey(_ command: MailKeyCommand, messageID: String) {
        guard mailKeyFocus == .list else {
            composeFromReader(command, messageID: messageID)
            return
        }
        guard openListRowByKey(messageID) else { return }
        pendingKeyCompose = PendingKeyCompose(command: command, messageID: messageID, startedAt: Date())
    }

    /// Runs a reply waiting on its conversation, once the reader shows its thread
    /// (`PendingKeyCompose.step`). Back on the list, another conversation, or a thread that
    /// never loads drops it.
    private func fulfilPendingKeyCompose() {
        guard var pending = pendingKeyCompose else { return }
        var openMessageID: String?
        if case let .reader(open, _) = mailbox.mailboxNavigation.route { openMessageID = open }
        let thread = listViewModel.thread(for: mailbox.selectedDestination)
        let step = pending.step(
            openMessageID: openMessageID, selectedMessageID: mailbox.selectedMessageID,
            threadHasMessage: thread.messages.contains { $0.id == pending.messageID }, now: Date()
        )
        switch step {
        case .wait: pendingKeyCompose = pending
        case .drop: pendingKeyCompose = nil
        case .compose:
            pendingKeyCompose = nil
            composeFromReader(pending.command, messageID: pending.messageID)
        }
    }

    /// Reply, Reply All (Reply where there is no one else to answer) or Forward on the open
    /// conversation, as its header's menu offers them. False while its thread hasn't loaded.
    @discardableResult
    private func composeFromReader(_ command: MailKeyCommand, messageID: String) -> Bool {
        let thread = listViewModel.thread(for: mailbox.selectedDestination)
        guard thread.messages.contains(where: { $0.id == messageID }) else { return false }
        let canReply = SourceVerifiedReplyTarget.recipient(selectedMessageID: messageID, thread: thread) != nil
        let lastID = thread.messages.last?.id
        session.autoDraftCard?.show(messageID: lastID)
        let cardShown = AutoDraftCardModel.showsCard(
            draftMessageID: session.autoDraftCard?.draft?.messageID.rawValue, lastMessageID: lastID,
            composerOpen: compose.isPresented,
            hasParkedDraft: compose.draftOffer(in: thread) != nil
        )
        if MailKeyDispatch.opensAutoDraft(command, messageID: messageID, lastMessageID: lastID, cardShown: cardShown) {
            openAutoDraft(in: thread, replyAll: command == .replyAll && session.offersReplyAll(toMessageID: messageID, in: thread))
            return true
        }
        switch command {
        case .reply:
            if canReply { presentReply(to: messageID, in: thread) }
        case .replyAll:
            guard canReply else { break }
            if session.offersReplyAll(toMessageID: messageID, in: thread) {
                presentCompose(.replyAll(messageID: messageID))
            } else {
                presentReply(to: messageID, in: thread)
            }
        case .forward:
            presentCompose(.forward(messageID: messageID))
        default:
            break
        }
        return true
    }

    // MARK: Selection

    /// ⇧J/⇧K: moves the focus to the next or previous row and extends the selection from its
    /// anchor (the focused row, when nothing is selected yet) to there.
    private func extendSelectionByKey(down: Bool) {
        guard mailKeyFocus == .list else { return }
        let ordered = mailbox.scrollRuntime.orderedMessageIDs
        let focused = mailbox.selectedMessageID.flatMap { ordered.contains($0) ? $0 : nil }
        mailbox.seedSelectionFromFocus(orderedIDs: ordered)
        guard let target = MailKeyDispatch.adjacent(down ? .next : .previous, current: focused, orderedIDs: ordered)
        else { return }
        mailbox.selection.extend(to: target, orderedIDs: ordered)
        mailbox.selectedMessageID = target
        listKeyRequest = MailboxListKeyRequest(messageID: target, opens: false, serial: (listKeyRequest?.serial ?? 0) &+ 1)
    }

    /// A row's ⌘-click (in or out of the selection) or ⇧-click (the range from the anchor),
    /// starting from the focused row when nothing is selected yet.
    private func selectListRow(_ messageID: String, extending: Bool) {
        mailbox.clickSelect(messageID, extending: extending, orderedIDs: mailbox.scrollRuntime.orderedMessageIDs)
    }

    /// The selection bar shows: conversations are selected and the list (not the reader) shows.
    private var showsSelectionBar: Bool {
        MailSelectionRouting.showsBar(
            route: mailbox.mailboxNavigation.route,
            isMailbox: mailbox.selectedDestination.workAreaKind == .mailbox,
            selectionIsEmpty: mailbox.selection.isEmpty
        )
    }

    /// The selection bar: what applies to every selected conversation.
    private var selectionBarModel: MailSelectionBarModel? {
        guard showsSelectionBar else { return nil }
        let ids = mailbox.selection.ordered(in: mailbox.scrollRuntime.orderedMessageIDs)
        let rows = selectedRows(ids)
        return MailSelectionBarModel(count: ids.count, plan: selectionPlan(ids, rows: rows))
    }

    /// The selected conversations as the iPhone's selection bar plans them (`MailSelectionPlan`):
    /// the Done view offers Not done, Trash no Trash, Label and Move need one account.
    private func selectionPlan(_ ids: [String], rows: [String: MessageRowModel]) -> MailSelectionPlan {
        let listRole: MailboxFolder.Role? = if NotDone.listsDoneRows(rowsSource: mailbox.selectedRowsSource) {
            .archive
        } else if case .folder(let folder)? = mailbox.selectedRowsSource {
            folder.role
        } else {
            nil
        }
        let allowsMutations = session.allowsMailboxMutations()
        return MailSelectionPlan(listRole: listRole, rows: ids.map { id in
            let row = rows[id]
            return MailSelectionPlan.Row(id: id, accountID: session.menuAccount(forMessageID: id)?.id, context: MailActionContext(
                isUnread: row?.isUnread ?? false, isFlagged: row?.isFlagged ?? session.isMessageFlagged(id),
                allowsMutations: allowsMutations, offersPermanentDelete: session.offersPermanentDelete,
                folderRole: isDone(id) ? .archive : listRole, primaryRemoval: session.removalAction(forMessageID: id)
            ))
        })
    }

    /// The selected conversations' list rows, by ID.
    private func selectedRows(_ ids: [String]) -> [String: MessageRowModel] {
        let wanted = Set(ids)
        var rows: [String: MessageRowModel] = [:]
        for row in listViewModel.rows(for: mailbox.selectedDestination) where wanted.contains(row.id) { rows[row.id] = row }
        return rows
    }

    private func performSelectionBarAction(_ action: MailSelectionAction) {
        performOnSelection(action)
    }

    /// The bar's action for a key, where it has one: Spam and Mark Read are keys only.
    private static func selectionAction(for command: MailKeyCommand) -> MailSelectionAction? {
        switch command {
        case .done: .done
        case .notDone: .notDone
        case .remind: .remindMe
        case .star: .star
        case .label: .label
        case .move: .move
        case .trash: .trash
        default: nil
        }
    }

    /// The selected conversations still listed and not waiting on an action, in list order.
    private var actionableSelection: [String] {
        mailbox.selection.ordered(in: mailbox.scrollRuntime.orderedMessageIDs)
            .filter { !inboxMailActions.isPending(messageID: $0) }
    }

    /// E, ⇧E, H, S, L, V and # while conversations are selected, from a key or the bar: the
    /// shared executor, as the iPhone's bar runs it (each row resolved as its swipe would be,
    /// Label over every selected conversation). No confirmation, Trash included: the toast's
    /// Undo covers every removal. ! (Spam) and U (Mark Read) are the Mac's keys only.
    private func performOnSelection(_ command: MailKeyCommand) {
        if let action = Self.selectionAction(for: command) {
            performOnSelection(action)
            return
        }
        let ids = actionableSelection
        guard !ids.isEmpty else { return }
        let rows = selectedRows(ids)
        let folderPath = mailbox.selectedFolder?.path
        switch command {
        case .spam:
            let actions = ids.map { session.spamRowAction(forMessageID: $0, shownIn: folderPath).mailAction }
            guard let action = actions.compactMap({ $0 }).first else { return }
            performBatch(action, on: zip(ids, actions).filter { $0.1 == action }.map(\.0), scope: listActionScope)
        case .toggleRead:
            let anyUnread = ids.contains { rows[$0]?.isUnread ?? session.messageSummary($0).map { !$0.isSeen } ?? false }
            performBatch(anyUnread ? .markRead : .markUnread, on: ids)
        default:
            break
        }
    }

    private func performOnSelection(_ action: MailSelectionAction) {
        let ids = actionableSelection
        guard !ids.isEmpty else { return }
        let rows = selectedRows(ids)
        let directory = session.directory
        MailSelectionExecutor(
            batch: { mail, ids, folderName, isNotDone in
                // Removals take the list's scope (a conversation goes whole); Star the message's.
                performBatch(mail, on: ids, scope: mail.removesMessage ? listActionScope : .message,
                             folderName: folderName, isNotDone: isNotDone)
            },
            remindMe: { ids in
                // Beside the focused row, else the first selected one.
                let focused = mailbox.selectedMessageID.flatMap { ids.contains($0) ? $0 : nil }
                session.requestRemindMe(ids.map { MessageID($0) }, anchors: ([focused].compactMap { $0 } + ids).map { .row($0) })
            },
            label: { ids in
                // The palette over every selected conversation, from the focused one's account.
                let focused = mailbox.selectedMessageID.flatMap { ids.contains($0) ? $0 : nil }
                let ordered = ([focused].compactMap { $0 } + ids.filter { $0 != focused }).compactMap { rows[$0] }
                commandSurfaces.openLabels(for: ordered)
            },
            move: { ids in
                movePalette = MovePaletteRequest(
                    messageIDs: ids,
                    folders: commonMoveFolders(forMessageIDs: ids),
                    contextLine: ids.count == 1 ? (rows[ids[0]].map { "\($0.senderDisplayName ?? $0.sender) · \($0.subject)" } ?? "")
                        : "\(ids.count) conversations"
                )
            },
            inboxPath: { directory.inboxMailboxPath(forAccount: $0) }
        ).perform(action, on: selectionPlan(ids, rows: rows))
    }

    /// The folders every one of `messageIDs` can move to: the first one's account's, kept where
    /// each other conversation's account has a folder of the same path.
    private func commonMoveFolders(forMessageIDs messageIDs: [String]) -> [MailFolderRef] {
        guard let first = messageIDs.first else { return [] }
        var folders = moveFolders(forMessageID: first)
        for messageID in messageIDs.dropFirst() {
            let paths = Set(moveFolders(forMessageID: messageID).map(\.path))
            folders.removeAll { !paths.contains($0.path) }
        }
        return folders
    }

    /// A bulk action on `ids`, with one Undo. A removal that takes the focused row moves the
    /// focus on as E does (`AfterDone`), as part of the action, so Undo brings it back.
    private func performBatch(
        _ action: InboxMailAction, on ids: [String], scope: MailActionScope = .message, folderName: String? = nil,
        isNotDone: Bool = false
    ) {
        guard !ids.isEmpty else { return }
        var navigateAfter: (@MainActor () -> Void)?
        if action.removesMessage, let focused = mailbox.selectedMessageID, ids.contains(focused) {
            let leaving = Set(ids)
            let remaining = mailbox.scrollRuntime.orderedMessageIDs.filter { !leaving.contains($0) || $0 == focused }
            // Done follows Settings › General; any other removal keeps the focus beside the row.
            let next = action == .archive
                ? AfterDone.listSelection(after: focused, in: remaining, preference: afterDonePreference)
                : AfterDone.listNeighbor(after: focused, in: remaining)
            if let next {
                navigateAfter = { mailbox.selectedMessageID = next }
            }
        }
        let shownIn = mailbox.selectedFolder?.path
        // Read now: a key's surface (`byShortcut`) is over by the time the task runs.
        let surface = messageActions.actingSurface
        Task {
            _ = await messageActions.performBatch(
                action, messageIDs: ids, shownIn: shownIn, folderName: folderName, navigateAfter: navigateAfter, scope: scope,
                isNotDone: isNotDone, surface: surface
            )
        }
    }

    /// # or ! on the list's focused row: the focus moves to its neighbour (the next row, else
    /// the previous) as part of the action, so Undo brings it back, rather than falling to the
    /// first row once the row leaves. Nil in the reader, or for a row that isn't the focused one.
    private func listFocusAfterRemoving(_ messageID: String) -> (@MainActor () -> Void)? {
        guard mailKeyFocus == .list, mailbox.selectedMessageID == messageID,
              let next = AfterDone.listNeighbor(after: messageID, in: mailbox.scrollRuntime.orderedMessageIDs)
        else { return nil }
        return { mailbox.selectedMessageID = next }
    }

    /// Done: archives the conversation. Done on the open one then opens the next on the list
    /// (the previous at the end), or goes back to the list, as Settings › General says.
    /// In the list, E selects the next row instead (without opening it).
    /// Mute's Done (`isMute`) says Muted on its toast, and `onUndo` runs if it is undone.
    /// Returns whether it marked the conversation Done.
    @discardableResult
    private func markDone(
        _ messageID: String, isMute: Bool = false, onUndo: (@MainActor () -> Void)? = nil
    ) -> Bool {
        // Already Done: nothing to do (the header's Done is disabled then).
        guard !isDone(messageID) else { return false }
        guard case let .reader(openMessageID, returnContext) = mailbox.mailboxNavigation.route,
              openMessageID == messageID else {
            let next = AfterDone.listSelection(
                after: messageID, in: mailbox.scrollRuntime.orderedMessageIDs, preference: afterDonePreference
            )
            // The action clears the focus; with the list preference it stays cleared. Moving it
            // on as part of the action lets Undo put it back on this row.
            let selectNext: (@MainActor () -> Void)? = if let next {
                { mailbox.selectedMessageID = next }
            } else {
                nil
            }
            messageActions.perform(
                .archive, messageID: messageID, isMute: isMute, onUndo: onUndo, navigateAfter: selectNext,
                scope: listActionScope
            )
            return true
        }
        // Before the action, which takes the conversation off the list. Opening the next one
        // is part of the action, so Undo reopens this one.
        let target = AfterDone.target(
            after: messageID, in: mailbox.scrollRuntime.orderedMessageIDs, preference: afterDonePreference
        )
        messageActions.perform(.archive, messageID: messageID, isMute: isMute, onUndo: onUndo, navigateAfter: {
            if case let .open(next) = target {
                session.openMailboxMessage(
                    next, destination: mailbox.selectedDestination, from: returnContext, keepingFolder: true
                )
            }
        }, scope: readerActionScope)
        return true
    }

    /// ⇧⌘↩ Send & Done: the conversation shows Done at once, as E does (its row goes, and the
    /// open one gives way to the next), held on the send. The core marks it Done once the send went out
    /// (`CoreSendAndDone`); the window commits then, with Done's toast and the core's Undo. Undoing the send, or a
    /// send that fails, brings the row and the place the user was back. A conversation the user has left is Done
    /// where it is. Without the core's Send & Done, the window makes the Done itself once the send went out.
    private func markDoneAfterSend(_ messageID: String, gate: SendAndDoneGate) {
        let ordered = mailbox.scrollRuntime.orderedMessageIDs
        if case let .reader(openMessageID, returnContext) = mailbox.mailboxNavigation.route,
           openMessageID == messageID
            || listViewModel.thread(for: mailbox.selectedDestination).messages.contains(where: { $0.id == messageID }) {
            gate.reach = .of(scope: readerActionScope)
            guard !inboxMailActions.isPending(messageID: openMessageID), !isDone(openMessageID) else { return }
            let target = AfterDone.target(after: openMessageID, in: ordered, preference: afterDonePreference)
            messageActions.performSendAndDone(messageID: openMessageID, gate: gate, scope: readerActionScope, navigateAfter: {
                if case let .open(next) = target {
                    session.openMailboxMessage(
                        next, destination: mailbox.selectedDestination, from: returnContext, keepingFolder: true
                    )
                }
            })
            return
        }
        gate.reach = .of(scope: readerActionScope)
        guard !inboxMailActions.isPending(messageID: messageID), !isDone(messageID) else { return }
        let next: String? = mailbox.selectedMessageID == messageID
            ? AfterDone.listSelection(after: messageID, in: ordered, preference: afterDonePreference) : nil
        let selectNext: (@MainActor () -> Void)? = if let next {
            { mailbox.selectedMessageID = next }
        } else {
            nil
        }
        messageActions.performSendAndDone(messageID: messageID, gate: gate, scope: readerActionScope, navigateAfter: selectNext)
    }

    /// Not done: moves the conversation back to its account's Inbox; its toast says Not done.
    private func markNotDone(_ messageID: String) {
        guard let accountID = session.menuAccount(forMessageID: messageID)?.id else { return }
        let inbox = session.directory.inboxMailboxPath(forAccount: accountID)
        messageActions.perform(.move(to: inbox), messageID: messageID, isNotDone: true, scope: actionScope(of: messageID))
    }

    /// The context menu's Not done for a list row, where it offers one.
    private func notDoneHandler(_ messageID: String) -> (@MainActor () -> Void)? {
        guard offersNotDone(forListRow: messageID) else { return nil }
        return { markNotDone(messageID) }
    }

    /// A list row offers Not done only in the Done view (or the archive folder), and only
    /// while it is Done.
    private func offersNotDone(forListRow messageID: String) -> Bool {
        NotDone.offersForListRow(rowsSource: mailbox.selectedRowsSource, copyRoles: copyRoles(ofMessage: messageID))
    }

    /// Whether the conversation is Done: in the account's archive and not in its Inbox.
    private func isDone(_ messageID: String) -> Bool {
        NotDone.isDone(copyRoles: copyRoles(ofMessage: messageID))
    }

    /// The roles of every folder the message has a copy in; without that record, the folder
    /// it is shown from (the open folder's, else its own).
    private func copyRoles(ofMessage messageID: String) -> [MailboxFolder.Role?] {
        session.copyRoles(ofMessage: messageID, shownIn: mailbox.selectedFolder?.path)
    }

    /// The strip under the work area, right of the rail: the selection bar while conversations
    /// are selected (even with the hints hidden), else the hints; nothing while hidden.
    @ViewBuilder
    private var hintStripInset: some View {
        if let selectionBarModel {
            MailSelectionBar(model: selectionBarModel, perform: performSelectionBarAction, clear: mailbox.clearSelection)
        } else if hintStripVisible || hintStripStatus != nil || tutorial.line != nil {
            HintStrip(
                hints: hintStripVisible ? hintStripHints : [], statusLine: hintStripStatus, coach: tutorial.line,
                onContinue: tutorial.continueTour, onEndTour: tutorial.end
            )
        }
    }

    /// The strip's status line: a bulk Done committing (held at least two seconds), else a long
    /// sync's progress (spec §4.3). A routine sync and a change waiting to leave are the header's
    /// indicator (`MailSyncIndicatorView`).
    private var hintStripStatus: String? {
        InboxStatusLine.macText(
            bulkCommit: messageActions.shownBulkCommitStatus, activities: activity.activities,
            fallback: autoDoneStatus, retryNote: activity.retryNote
        )
    }

    /// The hints for where the keyboard is: compose, the Ask panel, or the route.
    private var hintStripHints: [ShortcutHint] {
        let context = HintStripContent.context(
            route: mailbox.mailboxNavigation.route,
            isCalendar: mailbox.selectedDestination.workAreaKind == .calendar,
            composeFocused: hintComposeFocused,
            askFocused: isAIInspectorPresented && inspectorSlot == .askMail && shownRightPanelSlot == .ask && hintAskPanelFocused,
            calendarFormOpen: hintCalendarFormOpen,
            calendarHasWeek: !calendarAccess.replacesWeek,
            searchOpen: searchController.isPresented,
            drawerOpen: drawerOverlayPresentation.wrappedValue,
            isApprovals: mailbox.selectedDestination.workAreaKind == .approvalQueue,
            // Reminders, Scheduled, Drafts and Not Sent: mail lists without the conversation keys.
            isUtilityList: mailbox.selectedDestination.workAreaKind == .scheduledMail || showsSavedDraftsList
        )
        // The reader's loaded thread: this runs on every render, so it reads no store.
        let thread = listViewModel.thread(for: mailbox.selectedDestination)
        let replyGoesToAll = context != .conversation || !thread.messages.contains { $0.id == keyMessageID }
            || session.offersReplyAll(toMessageID: keyMessageID, in: thread)
        return HintStripContent.hints(for: context, replyGoesToAll: replyGoesToAll, aiAvailable: session.composeAIMenu.isVisible)
    }

    /// H (Remind Me) can run now on the conversation the keys act on, as opposed to being shown.
    private var keyRemindCanRunNow: Bool {
        guard let id = keyMessageID else { return false }
        return session.remindMeRoute(for: [MessageID(id)]).canRunNow
    }

    /// The sidebar column and drawer for this window's width, pin and right panel.
    private var shellLayout: MailShellLayout {
        MailShellLayout.resolve(windowWidth: shellWindowWidth, drawerPinned: drawerPinned, rightPanelWidth: shellRightPanelWidth)
    }

    /// The right panel's width while it is open, which the pinned drawer leaves room for.
    private var shellRightPanelWidth: CGFloat? {
        rightPanelPresentation.isPresented ? AskMailPanelLayout.clamped(CGFloat(askMailPanelWidth)) : nil
    }

    /// The rail, and the drawer beside it while pinned.
    private func shellSidebar(viewModel: InboxViewModel, drawsChrome: Bool = false) -> some View {
        MailShellSidebar(
            layout: shellLayout,
            rail: MailRail(
                selection: mailbox.selectedDestination.workAreaKind == .calendar ? .calendar
                    : mailbox.selectedDestination == .approvalQueue ? .approvals : .mail,
                askOpen: rightPanelPresentation.isPresented && shownRightPanelSlot == .ask,
                approvalCount: approvalQueue.pendingItemCount + heldChangesWindow.pendingCount,
                select: { item in
                    // Mail and Calendar leave search for what they name; Ask opens beside it.
                    if item != .ask, searchController.isPresented { searchController.close() }
                    selectRailItem(item)
                }
            ),
            drawer: shellDrawer(viewModel: viewModel),
            drawsChrome: drawsChrome
        )
    }

    /// The drawer: the account switcher and the scope's mailboxes, pinned or floating.
    private func shellDrawer(viewModel: InboxViewModel) -> some View {
        MailDrawer(pinnedButTooNarrow: drawerPinned && !shellLayout.showsPinnedDrawer) {
            mailboxSidebar(viewModel: viewModel)
        }
    }

    /// Whether the folders and the right panel show, for the menus' Show/Hide titles.
    private var shellMenuState: MailShellMenuState {
        MailShellMenuState(
            foldersShown: shellLayout.showsPinnedDrawer || drawerOverlayPresentation.wrappedValue,
            rightPanelOpen: rightPanelPresentation.isPresented
        )
    }

    /// The floating drawer shows only while the layout doesn't pin it.
    private var drawerOverlayPresentation: Binding<Bool> {
        Binding(
            get: { isDrawerOverlayPresented && !shellLayout.showsPinnedDrawer },
            set: { isDrawerOverlayPresented = $0 }
        )
    }

    /// Measures the window for the layout, closes the floating drawer after a selection, and
    /// remembers the mail destination the rail's Mail returns to.
    private var shellTracking: MailShellTracking {
        MailShellTracking(
            windowWidth: $shellWindowWidth,
            drawerOverlayPresented: $isDrawerOverlayPresented,
            railMailSelection: $railMailSelection,
            selection: drawerSelection,
            scopeRawValue: accountScopeRawValue,
            showsPinnedDrawer: shellLayout.showsPinnedDrawer
        )
    }

    #if os(macOS)
    /// The account whose mail this window shows: the open folder's, else the drawer's scope's; nil for every account's.
    private var composeContextAccount: AccountID? {
        currentAccountScope.composeContextAccount(folder: mailbox.selectedFolder)
    }
    #endif

    /// The drawer's scope: the stored one while its account is still here, else All accounts.
    private var currentAccountScope: MailAccountScope {
        MailAccountScope.resolve(rawValue: accountScopeRawValue, accounts: session.directory.sections.map(\.id))
    }

    /// The drawer row the mail list shows.
    private var drawerSelection: MailDrawerItem {
        let selection = MailDrawerModel.selection(destination: mailbox.readerOrigin ?? mailbox.selectedDestination, rowsSource: mailbox.selectedRowsSource)
        return savedDraftsFilter.notSentOnly && selection == .destination(.drafts) ? .notSent : selection
    }

    /// Not Sent's count for the drawer's scope, as the iPhone's drawer counts it.
    private func reloadNotSentCount() {
        notSentCount = session.savedDraftCounts(in: currentAccountScope).notSent
    }

    /// Keeps the account scope true to the accounts and the mail list.
    private var accountScopeTracking: MailAccountScopeTracking {
        MailAccountScopeTracking(
            directory: session.directory,
            mailbox: mailbox,
            scopeRawValue: $accountScopeRawValue,
            selection: drawerSelection,
            opensRestoredScope: mailbox.selectedDestination.workAreaKind == .mailbox && notificationAccountInboxScope == nil,
            showsSmartInbox: aiProviderSettings.smartInboxEnabled,
            open: selectDrawerItem
        )
    }

    /// The drawer's contents for one account directory: the switcher and the scope's sections,
    /// with the Smart Inbox activity under them as the old sidebar had it.
    private func accountDrawer(
        viewModel: InboxViewModel, scheduled: ScheduledMailSidebarState, accounts: [MailboxAccountSection]
    ) -> some View {
        let scope = MailAccountScope.resolve(rawValue: accountScopeRawValue, accounts: accounts.map(\.id))
        let counts = scheduled.counts
        return VStack(spacing: 0) {
            StarredCountReader(model: session.starredCount) { starredCount in
                MailDrawerList(
                    scope: scope,
                    accounts: accounts,
                    sections: MailDrawerModel.sections(
                        scope: scope,
                        accounts: accounts,
                        unreadCounts: viewModel.sidebarUnreadCounts,
                        showsSmartInbox: aiProviderSettings.smartInboxEnabled,
                        showsNodeMailboxes: !scheduled.destinations.isEmpty,
                        nodeMailboxes: scheduled.destinations,
                        counts: counts,
                        // Starred's count is across accounts, so an account's row shows none.
                        starredCount: scope == .all ? starredCount : nil,
                        notSentCount: notSentCount,
                        labels: drawerAutoLabels
                    ),
                    selection: drawerSelection,
                    selectScope: { scope in
                        if searchController.isPresented { searchController.close() }
                        selectAccountScope(scope)
                    },
                    select: { item in
                        // The pinned drawer shows beside search: a mailbox picked there leaves it.
                        if searchController.isPresented { searchController.close() }
                        selectDrawerItem(item)
                    }
                )
            }
            // The iPhone drawer's signals: the scope, a composer closing, a refresh, a Send ending.
            .task(id: accountScopeRawValue) { reloadNotSentCount() }
            .onReceive(session.compose.$isPresented) { _ in reloadNotSentCount() }
            .onReceive(session.refreshBus.$revision) { _ in reloadNotSentCount() }
            .onReceive(session.draftSendChanges) { reloadNotSentCount() }
            if aiProviderSettings.smartInboxEnabled, let presentation = smartInboxActivityCoordinator.presentation {
                Divider()
                SmartInboxActivitySection(
                    presentation: presentation,
                    isActionInFlight: smartInboxActivityCoordinator.isActionInFlight,
                    actionMessage: smartInboxActivityCoordinator.actionMessage,
                    pause: { jobID in smartInboxActivityCoordinator.pause(jobID, locale: currentLocale) },
                    resume: { jobID in
                        Task { await smartInboxActivityCoordinator.resume(jobID, locale: currentLocale) }
                    }
                )
            }
        }
    }

    /// Stores the scope and opens its inbox. Search then looks in the scope's account.
    private func selectAccountScope(_ scope: MailAccountScope) {
        mailbox.clearSelection()
        accountScopeRawValue = scope.rawValue
        notificationAccountInboxScope = nil
        let inbox = MailDrawerModel.inbox(
            for: scope, accounts: session.directory.sections, showsSmartInbox: aiProviderSettings.smartInboxEnabled
        )
        if let inbox { selectDrawerItem(inbox) }
    }

    /// Opens what a drawer row names. Each clears a notification's account inbox scope.
    private func selectDrawerItem(_ item: MailDrawerItem) {
        savedDraftsFilter.select(item)
        switch item {
        case .notSent:
            sidebarDestinationSelection.wrappedValue = .drafts
        case .destination(let destination):
            sidebarDestinationSelection.wrappedValue = destination
        case .folder(let folder):
            notificationAccountInboxScope = nil
            mailbox.openFolder(folder)
        case .starred(let accountID):
            notificationAccountInboxScope = nil
            mailbox.openStarred(accountID: accountID)
        case .done(let accountID):
            notificationAccountInboxScope = nil
            mailbox.openDone(accountID: accountID)
        case .muted(let accountID):
            notificationAccountInboxScope = nil
            mailbox.openMuted(accountID: accountID)
        case .label(let id):
            notificationAccountInboxScope = nil
            mailbox.openLabel(id, accountID: currentAccountScope.accountID)
        case .unavailable:
            break
        }
    }

    private func selectRailItem(_ item: MailRailItem) {
        switch item {
        case .ask:
            openAskPanel()
        case .mail:
            guard MailRailItem.mailReturns(from: mailbox.selectedDestination) else { return }
            if let calendarReturn {
                returnToThread(calendarReturn)
            } else {
                // The last mail while the scope lists it, else the scope's inbox: the scope stays.
                selectDrawerItem(MailDrawerModel.railMailReturn(
                    last: railMailSelection, scope: currentAccountScope, accounts: session.directory.sections,
                    showsSmartInbox: aiProviderSettings.smartInboxEnabled
                ))
            }
        case .calendar:
            sidebarDestinationSelection.wrappedValue = .calendar
        case .approvals:
            sidebarDestinationSelection.wrappedValue = .approvalQueue
        case .settings:
            // A SettingsLink opens Settings itself.
            break
        }
    }

    /// The header above the mail list. ☰ shows whenever the pinned drawer is not showing, and
    /// opens the floating drawer without changing the pin setting. The split Inbox shows its
    /// split tabs, `+` and ⚙; any other list one tab naming it.
    private func mailListHeader(viewModel: InboxViewModel) -> some View {
        let presentation = mailboxHeaderPresentation(in: viewModel)
        let showsSplits = mailbox.showsSplitTabs
        // The saved drafts' list has no conversations to count: Not Sent counts what didn't go.
        let title = showsSavedDraftsList && savedDraftsFilter.notSentOnly ? MailDrawerEntry.notSent.title : presentation.title
        let count = showsSavedDraftsList ? (savedDraftsFilter.notSentOnly && notSentCount > 0 ? notSentCount : nil) : presentation.conversationCount
        let selectTab: ((String) -> Void)? = showsSplits ? { selectSplit(InboxSplitID($0)) } : nil
        let splitSettings: (() -> Void)? = showsSplits ? { openSplitSettings() } : nil
        // The split tabs' counts are observed here, not by the window: an archive's count change redraws the header.
        return SplitTabsObserver(splits: splitsModel) { splitTabs in
            MailListHeader(
                tabs: showsSplits
                    ? MailListHeaderModel.splitTabs(splitTabs)
                    : MailListHeaderModel.tabs(title: title, conversationCount: count),
                selectedTabID: showsSplits ? mailbox.selectedSplitID.rawValue : title,
                showsDrawerButton: !shellLayout.showsPinnedDrawer,
                statusLine: presentation.statusLine,
                statusAction: presentation.statusAction,
                toggleDrawer: { isDrawerOverlayPresented.toggle() },
                selectTab: selectTab,
                onNewSplit: showsSplits ? { openNewSplit() } : nil,
                onSplitSettings: splitSettings,
                onGetMeToZero: showsSplits ? { openGetMeToZero() } : nil,
                onCompose: { presentCompose(.new) },
                onSearch: { searchController.present(query: nil, accountScope: searchAccountScope) },
                // No Ask button here: the rail's Ask AI (⌥⌘A) is the one way in.
                onCommand: openCommandCenter,
                syncIndicator: MailSyncIndicatorView(activity: activity, queued: messageActions.queued, undoSend: session.undoSend)
            )
            // A two-finger swipe over the tabs goes to the next or previous split, as the
            // iPhone's split pill swipes (`InboxSplitSwipe`).
            .trackpadSwipe { step in
                guard showsSplits, let id = splitsModel.neighbour(of: mailbox.selectedSplitID, step: step) else { return }
                selectSplit(id)
            }
        }
    }

    /// Agent Approvals in the work area: the list header with the filters as its tabs, then
    /// the requests beside the open review.
    private var approvalsWorkspace: some View {
        ApprovalsMacWorkspace(
            viewModel: approvalQueue,
            heldChanges: session.heldChanges,
            filter: $selectedApprovalFilter,
            selectedRequestID: $selectedApprovalRequestID
        ) {
            MailListHeader(
                tabs: MailListHeaderModel.approvalTabs(items: approvalQueue.items, heldPending: heldChangesWindow.pendingCount),
                selectedTabID: selectedApprovalFilter.rawValue,
                showsDrawerButton: !shellLayout.showsPinnedDrawer,
                toggleDrawer: { isDrawerOverlayPresented.toggle() },
                selectTab: { id in
                    if let filter = ApprovalQueueFilter(rawValue: id) { selectedApprovalFilter = filter }
                },
                onCompose: { presentCompose(.new) },
                onSearch: { searchController.present(query: nil, accountScope: searchAccountScope) },
                onCommand: openCommandCenter
            )
        }
        .mailTitleBarBand()
    }

    /// Shows a split tab's list, from the top.
    private func selectSplit(_ id: InboxSplitID) {
        guard id != mailbox.selectedSplitID else { return }
        mailbox.selectedSplitID = id
    }

    /// `+` and ⌘K › New Split: the split library. From ⌘K it opens on a filter for the
    /// focused conversation's sender, when there is one.
    private func openNewSplit(prefillingSender: Bool = false) {
        let sender = prefillingSender
            ? commandTargetMessageID.flatMap { session.muteSenderAddress(forMessageID: $0) }
            : nil
        splitLibraryRoute = sender.map { .filter(splitLibrary.draftFilter(prefillSender: $0)) } ?? .library
    }

    /// ⚙ in the list header: Settings' split settings.
    private func openSplitSettings() {
        showSettings(Self.splitSettingsDestination)
    }

    /// ⌘K and ⚙'s menu: Get Me To Zero's sheet over the whole Inbox in the current account
    /// scope. Confirming marks the selected conversations Done as one batch in this window, with
    /// a 30 s Undo; the hint strip says "Marking 1,240 Done…" while it commits.
    private func openGetMeToZero() {
        guard let select = session.selectInboxOlderThan else { return }
        getMeToZero = GetMeToZeroModel(select: select) { [messageActions] selection, sweep in
            GetMeToZeroModel.markDone(selection, sweep: sweep, with: messageActions)
        }
    }

    /// Onboarding's step changed (or this window appeared): the tour starts in the first window
    /// that claims it, then Get Me To Zero; a window that didn't claim it shows the mail as usual.
    private func syncTour() {
        guard let onboarding else { return }
        switch onboarding.step {
        case .tutorial:
            guard !tutorial.isActive,
                  onboarding.claimTour(window: mailboxWindowID, windowNumber: mailWindowRef.window?.windowNumber) else { return }
            startTour(onboarding)
        case .getMeToZero:
            guard getMeToZero == nil,
                  onboarding.claimTour(window: mailboxWindowID, windowNumber: mailWindowRef.window?.windowNumber) else { return }
            openGetMeToZero()
            // Nothing to show it over (no store-backed Inbox): onboarding is complete.
            if getMeToZero == nil { onboarding.getMeToZeroDismissed() }
        default:
            break
        }
    }

    /// The tour over the real Important split: E really marks Done (with Undo).
    private func startTour(_ onboarding: OnboardingModel) {
        tutorial.connect(
            remindCanRunNow: { keyRemindCanRunNow },
            inboxHasRows: { !mailbox.scrollRuntime.orderedMessageIDs.isEmpty },
            isSyncing: { isListLoading || InboxStatusLine.text(activities: activity.activities) != nil },
            readerIsOpen: { mailKeyFocus == .reader },
            composeFocused: { ComposeCommandRouting.isComposeFocused },
            focusedCanReply: { keyMessageID.map(canReply(toMessageID:)) ?? false },
            replyCandidate: { mailbox.scrollRuntime.orderedMessageIDs.first(where: canReply(toMessageID:)) },
            focusConversation: { messageID in
                if mailKeyFocus == .reader { mailbox.returnToList() }
                mailbox.selectedMessageID = messageID
            },
            replyGoesToAll: {
                keyMessageID.map { session.offersReplyAll(toMessageID: $0, in: session.conversationThread($0)) } ?? false
            },
            onFinish: { [weak onboarding] ending in
                onboarding?.tourEnded(ending)
                syncTour()
            }
        )
        if mailKeyFocus == .reader { mailbox.returnToList() }
        // A multi-selection would hide the coach line and widen E to all of it.
        mailbox.clearSelection()
        let inbox = MailDrawerModel.inbox(
            for: currentAccountScope, accounts: session.directory.sections, showsSmartInbox: aiProviderSettings.smartInboxEnabled
        )
        if let inbox { selectDrawerItem(inbox) }
        mailbox.selectedSplitID = .important
        // The list reads its rows first; the tour then starts on mail or waits for it.
        Task { @MainActor in
            try? await Task.sleep(for: .milliseconds(500))
            focusListIfSettled()
            tutorial.start()
        }
    }

    /// The reader's rule for its Reply button, without opening the conversation.
    private func canReply(toMessageID messageID: String) -> Bool {
        guard let thread = session.conversationThread(messageID) else { return false }
        return SourceVerifiedReplyTarget.recipient(selectedMessageID: messageID, thread: thread) != nil
    }

    /// Splits are in use: a store-backed session with Smart Inbox on (`showsSplitTabs`'
    /// conditions, wherever the list is).
    private var usesSplits: Bool {
        mailbox.supportsSplits && mailbox.smartInboxEnabled && splitsModel.isConnected
    }

    /// The sender Move to Important / Move to Split pins for `messageID`'s conversation; nil
    /// for one of the user's own addresses or without splits.
    private func splitSender(forMessageID messageID: String) -> String? {
        guard usesSplits else { return nil }
        return session.muteSenderAddress(forMessageID: messageID)
    }

    /// ⌘K, "…" and the contact pane: pins the conversation's sender (nil clears the pin), with
    /// its Undo on the ledger (the toast, and Z). The tabs and lists reload at once.
    private func moveSender(forMessageID messageID: String, to target: SenderSplitTarget?) {
        guard let sender = splitSender(forMessageID: messageID) else { return }
        moveSender(address: sender, to: target)
    }

    /// Pins an address (the Contact pane's person) to Important or a split; nil clears the pin.
    private func moveSender(address sender: String, to target: SenderSplitTarget?) {
        do {
            try splitsModel.moveSender(sender, to: target)
        } catch {
            unsubscribe.showStatus(SplitLibraryModel.message(for: error))
        }
    }

    /// Go to <split>: the scope's inbox, as G I opens it, then that tab.
    private func goToSplit(_ id: InboxSplitID) {
        let scope = currentAccountScope
        let sections = MailDrawerModel.sections(
            scope: scope, accounts: session.directory.sections, unreadCounts: SidebarUnreadCounts(rows: []),
            showsSmartInbox: aiProviderSettings.smartInboxEnabled, showsNodeMailboxes: false
        )
        let target = MailKeyDispatch.splitTarget(id, tabs: splitsModel.tabs.map(\.id), scope: scope, sections: sections)
        if let item = target.item { selectDrawerItem(item) }
        mailbox.selectedSplitID = target.split
    }

    /// Where ⚙ goes: Settings › Inbox, whose first section is the splits.
    static let splitSettingsDestination: PlainpostSettingsDestination = .section(.inbox)

    /// ⌘⌥S: pins or unpins the drawer; in a window too narrow for a pinned drawer, shows or
    /// hides the floating one instead.
    private func toggleDrawer() {
        switch MailShellLayout.drawerToggleAction(
            windowWidth: shellWindowWidth, drawerPinned: drawerPinned, rightPanelWidth: shellRightPanelWidth
        ) {
        case .togglePin:
            isDrawerOverlayPresented = false
            drawerPinned.toggle()
        case .toggleOverlay:
            isDrawerOverlayPresented.toggle()
        }
    }
    #endif

    /// Settings on a page: on the Mac the Settings window (the one ⌘, opens), never a page in
    /// the mail window; on iPad Settings in this window.
    private func showSettings(_ destination: PlainpostSettingsDestination?) {
        #if os(macOS)
        if let destination { SettingsSectionRequests.shared.request(destination: destination) }
        openSettingsWindow()
        #else
        if let destination { selectedSettingsDestination = destination }
        mailbox.setDestination(.settings)
        #endif
    }

    @ViewBuilder
    private func mailboxSidebar(viewModel: InboxViewModel) -> some View {
        if let scheduledMail = session.scheduledMail {
            ScheduledMailSidebarHost(model: scheduledMail) { scheduled in
                snoozedSidebar(viewModel: viewModel, scheduled: scheduled)
            }
        } else {
            snoozedSidebar(viewModel: viewModel, scheduled: ScheduledMailSidebarState(model: nil))
        }
    }

    /// The sidebar, with the live reminders in the Reminders badge.
    @ViewBuilder
    private func snoozedSidebar(viewModel: InboxViewModel, scheduled: ScheduledMailSidebarState) -> some View {
        if let snoozedMail = session.snoozedMail {
            SnoozedMailSidebarHost(model: snoozedMail, base: scheduled) { state in
                accountSidebar(viewModel: viewModel, scheduled: state)
            }
        } else {
            accountSidebar(viewModel: viewModel, scheduled: scheduled)
        }
    }

    private func accountSidebar(viewModel: InboxViewModel, scheduled: ScheduledMailSidebarState) -> some View {
        AccountDirectorySidebar(directory: session.directory, mailbox: mailbox) { sections in
            #if os(macOS)
            // The Mac shell's drawer: the account switcher and the scope's mailboxes.
            accountDrawer(viewModel: viewModel, scheduled: scheduled, accounts: sections)
            #else
            PlainpostSidebar(
                selection: sidebarDestinationSelection,
                viewModel: viewModel,
                smartInboxActivity: smartInboxActivityCoordinator.presentation,
                smartInboxActivityActionInFlight: smartInboxActivityCoordinator.isActionInFlight,
                smartInboxActivityActionMessage: smartInboxActivityCoordinator.actionMessage,
                pauseSmartInbox: { jobID in
                    smartInboxActivityCoordinator.pause(jobID, locale: currentLocale)
                },
                resumeSmartInbox: { jobID in
                    Task {
                        await smartInboxActivityCoordinator.resume(jobID, locale: currentLocale)
                    }
                },
                showsCalendar: true,
                smartInboxEnabled: aiProviderSettings.smartInboxEnabled,
                accountSections: sections,
                selectedFolder: mailbox.selectedFolder,
                openFolder: { folder in
                    notificationAccountInboxScope = nil
                    mailbox.openFolder(folder)
                    #if os(iOS)
                    compactMailboxColumn = .detail
                    #endif
                },
                showsStarred: mailbox.showsStarred,
                openStarred: {
                    notificationAccountInboxScope = nil
                    mailbox.openStarred()
                    #if os(iOS)
                    compactMailboxColumn = .detail
                    #endif
                },
                starredCount: session.starredCount,
                scheduledMailDestinations: scheduled.destinations,
                scheduledMailCounts: scheduled.counts
            )
            #endif
        }
    }

    #if os(macOS)
    /// The mailbox window's title: the open conversation's subject, else the mailbox's name.
    private func macMailWindowTitle(viewModel: InboxViewModel) -> String {
        if case .reader = mailbox.mailboxNavigation.route {
            let thread = viewModel.thread(for: mailbox.selectedDestination)
            if !thread.messages.isEmpty { return thread.subject }
        }
        return mailbox.selectedDestination.title
    }
    #endif

    @ViewBuilder
    private func mailboxWorkspace(viewModel: InboxViewModel) -> some View {
        #if os(iOS)
        NavigationStack {
            primaryColumn(viewModel: viewModel)
                .navigationDestination(
                    isPresented: Binding(
                        get: {
                            if case .reader = mailbox.mailboxNavigation.route { return true }
                            return false
                        },
                        set: { isPresented in
                            if !isPresented { mailbox.returnToList() }
                        }
                    )
                ) {
                    workArea(viewModel: viewModel)
                        .navigationTitle(mailbox.selectedDestination.title)
                        .navigationBarTitleDisplayMode(.inline)
                }
                .toolbar {
                    if Self.showsMailboxToolbar(showsAIInspector: isAIInspectorPresented) {
                        mailboxToolbar(viewModel: viewModel)
                    }
                }
        }
        #else
        AskMailReviewHost(
            chat: session.agentChat,
            showsList: { if case .list = mailbox.mailboxNavigation.route { true } else { false } }(),
            open: { openAskMailReviewMessage($0) }
        ) {
            Group {
                switch mailbox.mailboxNavigation.route {
                case .list:
                    primaryColumn(viewModel: viewModel)
                case .reader:
                    workArea(viewModel: viewModel)
                }
            }
            .overlay(alignment: .topTrailing) {
                // In Calendar the week shows the form; two popovers would both own its dismissal.
                if mailbox.selectedDestination.workAreaKind != .calendar, let calendarCreates {
                    CalendarConversationFormAnchor(
                        coordinator: calendarCreates, suggestions: session.recipientSuggestions,
                        owner: ObjectIdentifier(calendarCommands)
                    )
                }
            }
        }
        .toolbar {
            if Self.showsMailboxToolbar(showsAIInspector: isAIInspectorPresented) {
                mailboxToolbar(viewModel: viewModel)
            }
        }
        #endif
    }

    static func messageLabelSurfaceDestination(
        for destination: PlainpostDestination
    ) -> String? {
        destination.workAreaKind == .mailbox ? destination.rawValue : nil
    }

    /// `archivePath` is the account's archive as the folder directory resolves it
    /// (`ArchiveMailbox`), so a Gmail account's is All Mail.
    static func mailboxSyncPath(for destination: PlainpostDestination, account: Account?, archivePath: String?) -> String? {
        destination == .sent
            ? account?.sentMailbox ?? destination.syncMailboxPath()
            : destination.syncMailboxPath(archivePath: archivePath)
    }

    static func minimumWindowWidth(showsAIInspector: Bool) -> CGFloat {
        #if os(iOS)
        0
        #else
        standardMinimumWindowWidth
        #endif
    }

    static func smartInboxCalendar(designNow: Date?, current: Calendar) -> Calendar {
        guard designNow != nil else { return current }

        var calendar = Calendar(identifier: .gregorian)
        if let zurich = TimeZone(identifier: "Europe/Zurich") {
            calendar.timeZone = zurich
        }
        calendar.locale = Locale(identifier: "en_US_POSIX")
        return calendar
    }

    static func smartInboxLocale(designNow: Date?, current: Locale) -> Locale {
        designNow == nil ? current : Locale(identifier: "en_US_POSIX")
    }

    static func shouldRefreshSmartInboxAfterAccountConnection(
        isRerunActive: Bool,
        aiGenerationAvailable: Bool
    ) -> Bool {
        !isRerunActive && aiGenerationAvailable
    }

    @ViewBuilder
    private func primaryColumn(viewModel: InboxViewModel) -> some View {
        #if os(iOS)
        if isAccountSetupRequired {
            VStack(alignment: .leading, spacing: 0) {
                if accountSetup.selectedProvider == nil {
                    Text("Connect an account")
                        .font(.headline)
                        .padding(.horizontal)
                        .padding(.top, 8)
                }
                AccountSetupWorkspace(viewModel: accountSetup)
            }
            .navigationTitle("Welcome")
        } else {
            primaryWorkArea(viewModel: viewModel)
        }
        #else
        primaryWorkArea(viewModel: viewModel)
        #endif
    }

    @ViewBuilder
    private func primaryWorkArea(viewModel: InboxViewModel) -> some View {
        switch mailbox.selectedDestination.workAreaKind {
        case .calendar:
            // The whole work area, so the hint strip stays at the window's foot: a page in
            // place of the week took only its own height, and the strip came up under it.
            calendarWorkspace
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        case .mailbox:
            let mailboxPath = Self.mailboxSyncPath(
                for: mailbox.selectedDestination, account: accountSetup.account,
                archivePath: accountSetup.account.flatMap { session.directory.archiveMailboxPath(forAccount: $0.id) }
            )
            let isMailboxSyncDisabled = mailboxPath.map(accountSetup.isMailboxSyncDisabled(path:)) ?? false
            let isMailboxSyncEnabling = mailboxPath == enablingMailboxPath
            let disabledMailboxSync = DisabledMailboxSyncPresentation.make(
                destination: mailbox.selectedDestination,
                isDisabled: (isMailboxSyncDisabled || isMailboxSyncEnabling)
                    && !(mailbox.selectedDestination == .sent && !viewModel.sentRows.isEmpty),
                isEnabling: isMailboxSyncEnabling
            )
            VStack(spacing: 0) {
            #if os(macOS)
            mailListHeader(viewModel: viewModel)
            // Under the tabs, in the list's flow: it never covers the header.
            if notificationPermission.shouldShowEnablementCallout {
                MacNotificationEnablementCallout(model: notificationPermission)
                    .transition(.opacity)
            }
            #endif
            if let failure = viewModel.mailboxLoadFailure {
                PlainpostNotice(.warning, message: failure, style: .strip) {
                    Button("Retry") {
                        Task {
                            invalidateInboxSnapshotHandler()
                            await inboxSnapshot.refresh(selectedMessageID: mailbox.selectedMessageID)
                        }
                    }
                    .buttonStyle(.plainpost(.secondary, size: .small))
                    .accessibilityIdentifier("mailbox.retry-load")
                }
                .accessibilityIdentifier("mailbox.load-failure")
            }
            if showsSavedDraftsList {
                // Drafts and Not Sent list the drafts saved in the composer, as mail rows.
                savedDraftsWorkspace
            } else {
            MailMessageListColumn(
                viewModel: viewModel,
                destination: mailbox.selectedDestination,
                searchQuery: "",
                selectedMessageID: $mailbox.selectedMessageID,
                mailActions: inboxMailActions,
                labelActions: messageLabelActions,
                quickActionFocus: commandSurfaces.quickActionFocus,
                openLabelCommandCenter: commandSurfaces.openLabels,
                performMessageAction: { messageActions.perform($0, messageID: $1, scope: listActionScope) },
                isLoadingMore: inboxSnapshot.isLoadingMore,
                loadMore: {
                    Task {
                        if mailbox.accountInboxSplit != nil {
                            await folderRows.loadMoreInbox(using: session.loadInboxSplitRows)
                            return
                        }
                        if mailbox.selectedFolder != nil {
                            await folderRows.loadMore(using: session.loadFolderRows)
                            return
                        }
                        if case .starred(let accountID)? = mailbox.selectedRowsSource {
                            await folderRows.loadMoreStarred(accountID: accountID, using: session.loadStarredRows)
                            return
                        }
                        if case .done(let accountID)? = mailbox.selectedRowsSource {
                            await folderRows.loadMoreDone(accountID: accountID, using: session.loadDoneRows)
                            return
                        }
                        if case .muted(let accountID)? = mailbox.selectedRowsSource {
                            await folderRows.loadMoreMuted(accountID: accountID, using: session.loadMutedRows)
                            return
                        }
                        if case let .label(id, accountID)? = mailbox.selectedRowsSource {
                            await folderRows.loadMoreLabel(id, accountID: accountID, using: session.loadLabelRows)
                            return
                        }
                        await inboxSnapshot.loadMore(
                            selectedMessageID: mailbox.selectedMessageID,
                            destination: mailbox.selectedDestination
                        )
                    }
                },
                olderMailFooter: listOlderMail.footer,
                olderMailTrigger: listOlderMail.trigger,
                loadOlderMail: { force in
                    listOlderMail.load(force: force, selectedMessageID: mailbox.selectedMessageID, using: session.loadOlderMail)
                },
                disabledMailboxSync: disabledMailboxSync,
                enableMailboxSync: {
                    guard let mailboxPath else { return }
                    Task {
                        enablingMailboxPath = mailboxPath
                        await accountSetup.enableMailboxSync(path: mailboxPath)
                        enablingMailboxPath = nil
                        refreshBus.bump()
                        invalidateInboxSnapshotHandler()
                        await inboxSnapshot.refresh(selectedMessageID: mailbox.selectedMessageID)
                    }
                },
                activeContext: mailbox.currentListContext(),
                openMessage: openListMessage,
                reportOrderedScrollItems: { items in
                    // Settled empty: loaded, with no rows and no more pages to read.
                    let hasMore = mailbox.selectedDestination == .sent ? viewModel.hasMoreSentRows : viewModel.hasMoreRows
                    mailbox.reportListRows(
                        items, isLoading: isListLoading,
                        settledEmpty: !isListLoading && items.isEmpty && !hasMore
                    )
                },
                reportScrollLocation: { context, location in
                    mailbox.saveScrollLocation(location, for: context)
                },
                resolveRestoration: mailbox.resolveRestoration,
                reportScrolling: inboxSnapshot.setListScrolling,
                scrollRuntime: mailbox.scrollRuntime,
                // The Done view keeps Done's empty state.
                emptyState: mailbox.showsDone ? PlainpostDestination.archive.utilityState
                    : mailbox.showsMuted ? MutedView.emptyState
                    : mailbox.shownLabelID != nil ? Self.labelListEmptyState : nil,
                inboxPlaceholder: inboxListPlaceholder,
                mutedSenders: mailbox.showsMuted ? MutedView.senders(in: mute.index) : [],
                unmuteSender: { sender in
                    Task { await mute.unmute(ruleID: sender.ruleID, restoreToInboxMessageID: nil) }
                },
                keyRequest: listKeyRequest,
                selectedMessageIDs: mailbox.selectedMessageIDs,
                selectRow: listSelectRow
            )
            // Only its own inputs redraw it, not every window update (see its Equatable).
            .equatable()
            .id(mailbox.currentListContext())
            .environment(
                \.plainpostNow,
                { [designNow] in designNow ?? Date() }
            )
            .environment(
                \.calendar,
                Self.smartInboxCalendar(designNow: designNow, current: currentCalendar)
            )
            .environment(
                \.locale,
                Self.smartInboxLocale(designNow: designNow, current: currentLocale)
            )
            }
            }
            #if os(macOS)
            // One surface up to the window's top edge, the header on the traffic lights' row:
            // a unified compact title bar, with no band of another colour above the list.
            .background(PlainpostTokens.Palette.canvas)
            .mailTitleBarBand()
            #endif
        case .approvalQueue:
            #if os(macOS)
            approvalsWorkspace
            #else
            ApprovalQueueListColumn(
                viewModel: approvalQueue,
                heldChanges: session.heldChanges,
                selectedFilter: $selectedApprovalFilter,
                selectedRequestID: $selectedApprovalRequestID
            )
            #endif
        case .scheduledMail:
            scheduledMailWorkArea
        case .settings:
            SettingsRootList(
                selection: $selectedSettingsDestination,
                accountRows: settingsAccountRows,
                navigation: .selection
            )
        case .aiIndexStatus:
            List {
                Section("On-device index") {
                    LabeledContent("State", value: viewModel.aiIndexStatus.title)
                    LabeledContent("Coverage", value: viewModel.aiIndexStatus.detail)
                    #if os(iOS)
                    LabeledContent("Privacy", value: "On this device")
                    #else
                    LabeledContent("Privacy", value: "On this Mac")
                    #endif
                }
            }
            .navigationTitle("AI Index Status")
            .navigationSplitViewColumnWidth(min: 260, ideal: 320, max: 420)
        }
    }

    private var settingsAccountRows: [SettingsAccountRow] {
        SettingsAccountRow.rows(accountSetup: accountSetup, host: settingsHost)
    }

    /// Drops an account page whose account is gone, or an empty selection, for the default page.
    private func reconcileSettingsDestination() {
        let reconciled = SettingsAccountRow.reconciledDestination(
            current: selectedSettingsDestination,
            rows: settingsAccountRows
        )
        if reconciled != selectedSettingsDestination { selectedSettingsDestination = reconciled }
    }

    @ViewBuilder
    private func detailColumn(viewModel: InboxViewModel) -> some View {
        Group {
            #if os(iOS)
            if isAccountSetupRequired {
                AccountSetupWorkspace(viewModel: accountSetup)
            } else {
                detailWorkArea(viewModel: viewModel)
            }
            #else
            detailWorkArea(viewModel: viewModel)
            #endif
        }
        .toolbar {
            if Self.showsMailboxToolbar(showsAIInspector: isAIInspectorPresented), !settingsStackOwnsToolbar {
                mailboxToolbar(viewModel: viewModel)
            }
        }
        #if os(iOS)
        // The ✦ popover points at the column's top trailing corner, under the toolbar, so it
        // shows even when ✦ itself sits in the navigation bar's More menu.
        .popover(
            isPresented: Binding(
                get: { conversationAIPopoverState.isPresented },
                set: { if !$0 { conversationAIPopoverState.close() } }
            ),
            attachmentAnchor: .point(.topTrailing),
            arrowEdge: .top
        ) {
            conversationAIPopover
        }
        .onChange(of: conversationAIReaderMessageID(in: viewModel)) { _, messageID in
            conversationAIPopoverState.readerDidShow(messageID)
        }
        .onDisappear { conversationAIPopoverState.close() }
        .toolbarBackground(PlainpostTokens.Palette.canvas, for: .navigationBar)
        .toolbarBackground(.visible, for: .navigationBar)
        #endif
    }

    @ViewBuilder
    private func detailWorkArea(viewModel: InboxViewModel) -> some View {
        switch mailbox.selectedDestination.workAreaKind {
        case .calendar:
            calendarWorkspace
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        case .mailbox:
            workArea(viewModel: viewModel)
        case .approvalQueue:
            ApprovalDetailPane(
                item: selectedApprovalItem,
                viewModel: approvalQueue
            )
        case .settings:
            // Account pages push Folders and Server Settings.
            let settingsDestination = selectedSettingsDestination
                ?? SettingsAccountRow.reconciledDestination(current: nil, rows: settingsAccountRows)
            NavigationStack {
                SettingsDetailWorkspace(
                    destination: settingsDestination,
                    accountSetup: accountSetup,
                    deviceAccount: deviceAccount,
                    nodeSettings: nodeSettings,
                    aiProviderSettings: aiProviderSettings,
                    translationSettings: translationSettings,
                    aiIndexStatus: viewModel.aiIndexStatus,
                    auditLog: auditLog,
                    mailRules: mailRules,
                    mailLabels: mailLabels,
                    mailTemplates: mailTemplates,
                    maintenance: mailMaintenance,
                    selection: $selectedSettingsDestination,
                    inboxSplits: splitsModel
                )
                #if os(iOS)
                // On iPad the stack owns the detail column's navigation bar, so the
                // column's toolbar and bar background go on the stack's root.
                .toolbar {
                    if Self.showsMailboxToolbar(showsAIInspector: isAIInspectorPresented) {
                        mailboxToolbar(viewModel: viewModel)
                    }
                }
                .toolbarBackground(PlainpostTokens.Palette.canvas, for: .navigationBar)
                .toolbarBackground(.visible, for: .navigationBar)
                #endif
            }
            // A new page starts a new stack, so a pushed Folders page doesn't outlive its account.
            .id(settingsDestination)
            .environment(\.plainpostCalendarAuthority, calendarAuthority)
            .environment(\.plainpostCalendarRecordStores, session.calendarRecordStores)
            #if os(macOS)
            .environment(\.openMailDestination, { mailbox.setDestination($0) })
            #endif
            .onChange(of: settingsAccountRows.map(\.destination), initial: true) {
                reconcileSettingsDestination()
            }
        case .aiIndexStatus:
            AIIndexStatusWorkspace(status: viewModel.aiIndexStatus)
        case .scheduledMail:
            EmptyState("Select a message", systemImage: "envelope", tint: MailEmptyStateTint.neutral)
        }
    }

    /// On iOS the Settings detail sits in its own NavigationStack, which carries the toolbar
    /// itself (see `detailColumn`); macOS keeps the column toolbar.
    private var settingsStackOwnsToolbar: Bool {
        #if os(iOS)
        !isAccountSetupRequired && mailbox.selectedDestination.workAreaKind == .settings
        #else
        false
        #endif
    }

    /// The Mac mailbox window has no toolbar: Compose, Search, Ask and ⌘K sit in the list
    /// header, so the list starts at the top of the window as in Superhuman.
    static func showsMailboxToolbar(showsAIInspector: Bool) -> Bool {
        #if os(macOS)
        false
        #else
        true
        #endif
    }

    /// The toolbar's message actions. On macOS they live in the conversation header instead.
    static let mailboxToolbarMessageActionIdentifiers: [String] = {
        #if os(macOS)
        []
        #else
        ["reply", "reply_all", "forward", "archive", "read_state", "delete"]
        #endif
    }()

    static let mailboxToolbarGlobalActionIdentifiers = [
        "compose",
        "ask_mail",
        "command_center",
    ]
    static let mailboxToolbarActionPlacement = MailboxToolbarActionPlacement.automatic

    static let mailboxToolbarIdentitySharedBackgroundVisibility: Visibility = .hidden
    static let mailboxToolbarControlSize: ControlSize = .regular
    static let mailboxRootMaximumWidth: CGFloat = .infinity
    static let mailboxRootMaximumHeight: CGFloat = .infinity

    static func mailboxToolbarGroupedItemIdentifiers(
        hasActionableMessage: Bool
    ) -> [[String]] {
        var groups: [[String]] = []
        if hasActionableMessage && !mailboxToolbarMessageActionIdentifiers.isEmpty {
            groups.append(mailboxToolbarMessageActionIdentifiers)
        }
        groups.append(mailboxToolbarGlobalActionIdentifiers)
        return groups
    }

    static func mailboxToolbarTrailingItemIdentifiers(
        hasActionableMessage: Bool
    ) -> [String] {
        mailboxToolbarGroupedItemIdentifiers(
            hasActionableMessage: hasActionableMessage
        )
        .flatMap { $0 }
    }

    /// On macOS the global capsule (Compose, Ask, ⌘K) always sits at the trailing edge, over
    /// Settings and Calendar too; without a spacer it would lead, over Settings' sidebar.
    static func mailboxToolbarSpacingPlan(
        isReader: Bool,
        hasActionableMessage: Bool,
        hasMailboxCluster: Bool
    ) -> MailboxToolbarSpacingPlan {
        #if os(macOS)
        let leadingToActions = true
        #else
        let leadingToActions = hasMailboxCluster
        #endif
        return MailboxToolbarSpacingPlan(
            leadingToActions: leadingToActions,
            messageActionsToGlobal: hasActionableMessage && !mailboxToolbarMessageActionIdentifiers.isEmpty
        )
    }

    /// The toolbar's leading items. On macOS the list header names the mailbox, so none lead;
    /// on iOS the list shows the identity.
    static func mailboxToolbarLeadingItemIdentifiers(isReader: Bool) -> [String] {
        #if os(macOS)
        []
        #else
        isReader ? [] : ["mailbox_identity"]
        #endif
    }

    private func mailboxHeaderPresentation(
        in viewModel: InboxViewModel
    ) -> MailboxHeaderPresentation {
        MailboxHeaderPresentation.make(
            // The Done view is All Inboxes narrowed to Done; its header says Done.
            title: shownListTitle,
            availableRows: viewModel.rows(
                for: mailbox.selectedDestination,
                matching: ""
            ),
            statusLine: nodeMailModeStatus.statusLine,
            statusAction: nodeMailModeStatus.statusAction
        )
    }

    @ToolbarContentBuilder
    private func mailboxToolbar(viewModel: InboxViewModel) -> some ToolbarContent {
        let actionableMessageID = self.actionableMessageID(in: viewModel)
        let selectedThread = viewModel.thread(for: mailbox.selectedDestination)
        let canReply = SourceVerifiedReplyTarget.recipient(
            selectedMessageID: actionableMessageID,
            thread: selectedThread
        ) != nil
        let offersReplyAll = session.offersReplyAll(toMessageID: actionableMessageID, in: selectedThread)
        let replyControls = ReplyMenuState(
            allowsMutations: session.allowsMailboxMutations(),
            hasThread: true,
            aiReplyAvailable: session.conversationAI.draftAvailability(readOnlyReason: nil).isAvailable,
            aiReplySourceMessageID: compose.aiReplySourceMessageID(in: selectedThread)
        )
        let routeIsReader = if case .reader = mailbox.mailboxNavigation.route {
            true
        } else {
            false
        }
        // Calendar and the other work areas keep the route they left; they are no reader.
        let isReader = routeIsReader && mailbox.selectedDestination.workAreaKind == .mailbox
        let hasMailboxCluster = mailbox.selectedDestination.workAreaKind == .mailbox
        let hasActionableMessage = isReader && actionableMessageID != nil
        let spacingPlan = Self.mailboxToolbarSpacingPlan(
            isReader: isReader,
            hasActionableMessage: hasActionableMessage,
            hasMailboxCluster: hasMailboxCluster
        )

        #if os(macOS)
        if isReader {
            ToolbarItem(placement: .navigation) {
                Button("Back", systemImage: "arrow.left") {
                    mailbox.returnToList()
                }
                .keyboardShortcut("[", modifiers: .command)
                .help("Back to message list (⌘[)")
                .accessibilityIdentifier("mailbox.reader.back-to-list")
            }
        }
        #endif

        #if os(iOS)
        if hasMailboxCluster {
            if !isReader {
                ToolbarItem(placement: .navigation) {
                    MailboxHeaderIdentity(
                        presentation: mailboxHeaderPresentation(in: viewModel)
                    )
                }
            }
        }
        #endif

        #if os(macOS)
        if spacingPlan.leadingToActions {
            ToolbarSpacer(
                .flexible,
                placement: Self.mailboxToolbarActionPlacement.nativeToolbarPlacement
            )
        }
        #endif

        #if os(iOS)
        // iOS gets plain toolbar buttons. A `ControlGroup` that lacks the room
        // (the reader on iPad beside its sidebar, or on iPhone) collapses into
        // an empty, unlabelled button, which hid these actions. Plain buttons
        // keep their icons and labels, and any that don't fit move into the
        // navigation bar's labelled More menu.
        if isReader, let actionableMessageID {
            ToolbarItemGroup(placement: Self.mailboxToolbarActionPlacement.nativeToolbarPlacement) {
                Button("Reply", systemImage: "arrowshape.turn.up.left") {
                    presentReply(to: actionableMessageID, in: selectedThread)
                }
                .keyboardShortcut("r", modifiers: [.command])
                .help("Reply (⌘R)")
                .disabled(!canReply)

                if offersReplyAll {
                    Button("Reply All", systemImage: "arrowshape.turn.up.left.2") {
                        presentCompose(.replyAll(messageID: actionableMessageID))
                    }
                    .help("Reply All")
                    .disabled(!canReply)
                    .accessibilityIdentifier("mailbox.reader.reply-all")
                }

                Button("Forward", systemImage: "arrowshape.turn.up.right") {
                    presentCompose(.forward(messageID: actionableMessageID))
                }
                .help("Forward")
                .accessibilityIdentifier("mailbox.reader.forward")

                if replyControls.showsDraftReplyWithAI {
                    Button("Draft Reply with AI", systemImage: "wand.and.sparkles") {
                        presentCompose(.replyDraftingWithAI(messageID: actionableMessageID))
                    }
                    .help("Draft Reply with AI")
                    .disabled(!replyControls.allowsDraftReplyWithAI)
                    .accessibilityIdentifier("mailbox.reader.draft-reply-ai")
                }

                Button("Done", systemImage: "checkmark.circle") {
                    messageActions.perform(.archive, messageID: actionableMessageID, scope: readerActionScope)
                }
                .help("Done")
                .disabled(inboxMailActions.isPending(messageID: actionableMessageID))

                Button(
                    selectedMessageIsUnread(in: viewModel)
                        ? "Mark as Read"
                        : "Mark as Unread",
                    systemImage: selectedMessageIsUnread(in: viewModel)
                        ? "envelope.open"
                        : "envelope.badge"
                ) {
                    messageActions.perform(
                        selectedMessageIsUnread(in: viewModel) ? .markRead : .markUnread,
                        messageID: actionableMessageID
                    )
                }
                .help(
                    selectedMessageIsUnread(in: viewModel)
                        ? "Mark as Read"
                        : "Mark as Unread"
                )
                .disabled(inboxMailActions.isPending(messageID: actionableMessageID))

                Button("Delete", systemImage: "trash") {
                    messageActions.perform(.delete, messageID: actionableMessageID, scope: readerActionScope)
                }
                .help("Delete")
                .disabled(inboxMailActions.isPending(messageID: actionableMessageID))

                flagButton(actionableMessageID: actionableMessageID, in: viewModel)
                moveMenu(actionableMessageID: actionableMessageID)

                // The popover hangs off the detail column, not this button: the button can
                // overflow into More and leave it without an anchor (Ruling 17).
                Button("Conversation AI", systemImage: "sparkles") {
                    conversationAIPopoverState.open(over: actionableMessageID)
                }
                .help("AI for this conversation")
                .accessibilityIdentifier("mailbox.reader.conversation-ai")
            }
        }

        #endif

        ToolbarItemGroup(placement: Self.mailboxToolbarActionPlacement.nativeToolbarPlacement) {
            Button("Compose", systemImage: "square.and.pencil", action: { presentCompose(.new) })
                .help("Compose a new message")
                .accessibilityIdentifier("mailbox.toolbar.compose")
            Button("Ask Mail", systemImage: "sparkles") {
                #if os(macOS)
                openAskPanel()
                #else
                toggleInspector(.askMail)
                #endif
            }
            #if os(macOS)
            .keyboardShortcut("a", modifiers: [.command, .option])
            .help("Ask Mail about the open conversation, or all your mail (⌥⌘A)")
            #else
            .help("Ask questions across your local mail")
            #endif
            .accessibilityIdentifier("mailbox.toolbar.ask-mail")
            Button("Command Center", systemImage: "command", action: openCommandCenter)
                .help("Command Center (⌘K)")
                .accessibilityIdentifier("mailbox.toolbar.command-center")
        }

    }

    private var selectedApprovalItem: ApprovalQueueItemModel? {
        let filtered = approvalQueue.items(matching: selectedApprovalFilter)
        return filtered.first { $0.id == selectedApprovalRequestID } ?? filtered.first
    }

    /// ⌘K, the menu and the toolbar's button: the Command Center, which the tour's ⌘K step
    /// waits for.
    private func openCommandCenter() {
        commandSurfaces.openGlobalCommandCenter()
        #if os(macOS)
        tutorial.didOpenCommandCenter()
        #endif
    }

    private func handleAppCommand(_ command: PlainpostAppCommand?) {
        guard let command else {
            return
        }

        if command.isWindowScoped {
            #if os(macOS)
            // Every window gets the command; only the key mailbox window acts on it.
            guard mailWindowRef.window?.isKeyWindow == true else { return }
            switch command {
            case .toggleDrawer:
                toggleDrawer()
            case .toggleRightPanel:
                rightPanelState = MailRightPanelModel.toggling(
                    rightPanelState, presentation: rightPanelPresentation, contextColumnFits: mailContextColumnFits
                )
            case .newAskChat:
                startNewAskChat()
            case .refreshMail:
                Task { await activity.retrySync() }
            default:
                // ⌃0 to ⌃9; past the last account they do nothing.
                if let index = command.accountShortcutIndex,
                   let scope = MailAccountScope.forShortcut(index, accounts: session.directory.sections.map(\.id)) {
                    selectAccountScope(scope)
                }
            }
            #endif
            return
        }

        #if os(iOS)
        if isAccountSetupRequired && command != .settings {
            mailbox.setDestination(.settings)
            selectedSettingsDestination = .section(.accounts)
            return
        }
        #endif

        switch command {
        case .compose:
            presentCompose(.new)
        case .commandCenter:
            openCommandCenter()
        case .focusSearch:
            searchController.present(query: nil, accountScope: searchAccountScope)
        case .smartInbox:
            mailbox.setDestination(.smartInbox)
        case .approvalQueue:
            mailbox.setDestination(.approvalQueue)
        case .settings:
            showSettings(nil)
        case .toggleDrawer, .toggleRightPanel, .newAskChat, .refreshMail, .allAccounts, .account1, .account2, .account3,
             .account4, .account5, .account6, .account7, .account8, .account9:
            // Window-scoped, handled above.
            break
        }
    }

    private func handleCommandCenterCommand(_ command: CommandCenterCommand) {
        #if os(macOS)
        if let action = CommandRegistry.action(forID: command.id) {
            switch action {
            case .key(let key):
                // The same code as the single key, so selection, toasts and Undo match.
                performMailKey(key)
            case .account(let scope):
                selectAccountScope(scope)
            case .addAccount:
                showSettings(.section(.accounts))
            case .settings:
                handleAppCommand(.settings)
            case .approvals:
                handleAppCommand(.approvalQueue)
            case .aiIndex:
                mailbox.setDestination(.aiIndexStatus)
            case .refreshMail:
                Task { await activity.retrySync() }
            case .smartInbox:
                handleAppCommand(.smartInbox)
            case .search:
                searchController.present(query: commandCenter.query, accountScope: searchAccountScope)
            case .muteSender:
                if let messageID = commandTargetMessageID { toggleMuteSender(messageID) }
            case .unsubscribe:
                if let messageID = commandTargetMessageID { beginUnsubscribe(messageID) }
            case .moveSender(let target):
                if let messageID = commandTargetMessageID { moveSender(forMessageID: messageID, to: target) }
            case .goToSplit(let id):
                goToSplit(id)
            case .newSplit:
                openNewSplit(prefillingSender: true)
            case .splitSettings:
                openSplitSettings()
            case .getMeToZero:
                openGetMeToZero()
            case .newEvent:
                beginNewEventInCalendar()
            case .goToCalendar:
                selectRailItem(.calendar)
            case .calendarSettings:
                openCalendarSettings()
            case .newAskChat:
                startNewAskChat()
            case .goToLabel(let id):
                selectDrawerItem(.label(id: id))
            }
            return
        }
        #endif
        switch command.id {
        case "search_mail":
            searchController.present(query: commandCenter.query, accountScope: searchAccountScope)
        case "go_smart_inbox":
            handleAppCommand(.smartInbox)
        case "go_drafts":
            #if os(macOS)
            // Every draft, also from Not Sent.
            selectDrawerItem(.destination(.drafts))
            #else
            mailbox.setDestination(.drafts)
            #endif
        case "open_approval_queue":
            handleAppCommand(.approvalQueue)
        case "open_settings":
            handleAppCommand(.settings)
        case "create_new_draft":
            presentCompose(.new)
        case "open_ai_index_status":
            mailbox.setDestination(.aiIndexStatus)
        default:
            break
        }
    }

    private var sidebarDestinationSelection: Binding<PlainpostDestination> {
        Binding(
            get: { mailbox.selectedDestination },
            set: { destination in
                notificationAccountInboxScope = nil
                mailbox.setDestination(destination)
                #if os(iOS)
                compactMailboxColumn = .detail
                #endif
            }
        )
    }

    #if os(iOS)
    private func reassertCompactMailboxDetailOnRouteChange() {
        let compactMailboxColumn = $compactMailboxColumn
        mailbox.onRouteChange = { _ in
            // The collapsed split view can choose its sidebar while SwiftUI
            // replaces the reader with the list. Reassert the source detail
            // after that replacement has been scheduled.
            Task { @MainActor in
                await Task.yield()
                compactMailboxColumn.wrappedValue = .detail
            }
        }
    }
    #endif

    /// The controller's open, after retiring the macOS command surfaces' mailbox source.
    private func openMailboxMessage(
        _ messageID: String,
        destination: PlainpostDestination,
        from context: MailboxListContext
    ) {
        session.openMailboxMessage(messageID, destination: destination, from: context)
    }

    /// A row in the mail list: the open folder, if any, stays open.
    private func openListMessage(_ messageID: String, from context: MailboxListContext) {
        session.openMailboxMessage(
            messageID, destination: mailbox.selectedDestination, from: context, keepingFolder: true
        )
    }

    private func openMailboxMessage(
        _ messageID: String,
        from context: MailboxListContext
    ) {
        openMailboxMessage(
            messageID,
            destination: mailbox.selectedDestination,
            from: context
        )
    }

    private func announceMailSearchScopeChange(_ announcement: String?) {
        guard let announcement, !announcement.isEmpty else { return }
#if os(macOS)
        NSAccessibility.post(
            element: NSApplication.shared,
            notification: .announcementRequested,
            userInfo: [
                .announcement: announcement,
                .priority: NSAccessibilityPriorityLevel.medium.rawValue
            ]
        )
#elseif canImport(UIKit)
        UIAccessibility.post(notification: .announcement, argument: announcement)
#endif
    }

    /// Calendar UI follows the Node's capability; a known enabled Node stays
    /// available through transient probe failures.
    private func probeCalendarAvailability() async {
        let authority = currentCalendarAuthority
        // Offline, the last calendars the week saw stand.
        let probe = await CalendarAccessProbe.read(
            authority, cache: authority.map { CalendarSnapshotCache(accountID: $0.accountID, appDataRoot: calendarAppDataRoot) },
            previous: calendarProbe.connections, wasRestoring: calendarProbe.storeRestoring,
            isGoogleAccount: settingsHost.calendarGoogleConsent?.isGoogleAccount)
        guard authority == nil || !Task.isCancelled else { return }
        calendarProbe = probe
    }

    private var calendarAuthorityIdentity: ObjectIdentifier? {
        guard let calendarAuthority else { return nil }
        return ObjectIdentifier(calendarAuthority)
    }

    /// An authority that came up from a press, ahead of the view's next update.
    private func adoptCalendarAuthority(_ authority: (any AccountCalendar)?) {
        guard let authority else { return }
        currentCalendarAuthority = authority
        calendarCreates = calendarCoordinator(authority)
    }

    private func connectCalendarCreates() {
        guard let calendarAuthority else {
            calendarCreates = nil
            return
        }
        calendarCreates = calendarCoordinator(calendarAuthority)
    }

    private func calendarCoordinator(_ authority: any AccountCalendar) -> CalendarCreateCoordinator {
        .shared(authority: authority, stores: session.calendarRecordStores, files: CalendarDeviceFiles(appDataRoot: calendarAppDataRoot))
    }

    @ViewBuilder private var calendarWorkspace: some View {
        #if os(macOS)
        if calendarAccess.replacesWeek, let copy = CalendarAccessCopy(route: calendarAccess, host: settingsHost, authority: currentCalendarAuthority) {
            CalendarAccessPage(copy: copy, perform: performCalendarPageAccess)
        } else if let calendarAuthority {
            CalendarWorkspace(authority: calendarAuthority, appDataRoot: calendarAppDataRoot, clock: calendarClock, openSettings: {
                showSettings(.section(.calendars))
            }, openThread: { _, messageID in
                guard !messageID.isEmpty else { return }
                // The mail the user was in, in the scope they were in.
                selectDrawerItem(MailDrawerModel.railMailReturn(
                    last: railMailSelection, scope: currentAccountScope, accounts: session.directory.sections,
                    showsSmartInbox: aiProviderSettings.smartInboxEnabled
                ))
                openListMessage(messageID, from: mailbox.currentListContext())
            }, selection: calendarReturn?.selection, backToThread: calendarReturn.map { context in
                { returnToThread(context) }
            }, creates: calendarCoordinator(calendarAuthority),
            suggestions: session.recipientSuggestions, commands: calendarCommands)
            .id(ObjectIdentifier(calendarAuthority))
            // The week's controls in the title bar band, on the traffic lights' row, as the mail
            // list's header and the right panel's are.
            .mailTitleBarBand()
        } else {
            ActionPrompt(
                systemImage: "calendar", title: "Calendar unavailable", message: NodeWording.current.calendarUnavailable,
                actions: [PlainpostPromptAction("Retry Calendar", identifier: "calendar.unavailable.retry") {
                    Task { await deviceAccount?.prepareCalendarAuthority() }
                }]
            )
        }
        #else
        EmptyView()
        #endif
    }

    @ViewBuilder
    private func workArea(viewModel: InboxViewModel) -> some View {
        #if os(iOS)
        if isAccountSetupRequired {
            AccountSetupWorkspace(viewModel: accountSetup)
        } else {
            mailWorkArea(viewModel: viewModel)
        }
        #else
        mailWorkArea(viewModel: viewModel)
        #endif
    }

    @ViewBuilder
    private var scheduledMailWorkArea: some View {
        #if os(macOS)
        // Under the list header every mailbox has: its title, compose, search, ⌘K.
        VStack(spacing: 0) {
            MailListHeader(
                tabs: MailListHeaderModel.tabs(title: mailbox.selectedDestination == .reminders ? "Reminders" : "Scheduled",
                                               conversationCount: nil),
                selectedTabID: nil,
                showsDrawerButton: !shellLayout.showsPinnedDrawer,
                toggleDrawer: { isDrawerOverlayPresented.toggle() },
                onCompose: { presentCompose(.new) },
                onSearch: { searchController.present(query: nil, accountScope: searchAccountScope) },
                onCommand: openCommandCenter
            )
            scheduledMailList
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .background(PlainpostTokens.Palette.canvas)
        .mailTitleBarBand()
        #else
        scheduledMailList
        #endif
    }

    @ViewBuilder
    private var scheduledMailList: some View {
        #if os(macOS)
        if mailbox.selectedDestination == .reminders {
            RemindersMailboxView(session: session, keyRequest: remindersKeyRequest)
        }
        #endif
        if mailbox.selectedDestination == .scheduled, let model = session.scheduledMail {
            ScheduledMailboxView(model: model) { row in
                Task {
                    // Read from the Node, so this works on a device that didn't schedule it.
                    guard let snapshot = await model.openForEdit(row) else { return }
                    presentCompose(.restore(snapshot))
                }
            }
        }
    }

    /// The list shows the drafts saved in the composer: unified Drafts, or Not Sent.
    private var showsSavedDraftsList: Bool {
        #if os(macOS)
        mailbox.selectedDestination == .drafts && mailbox.selectedRowsSource == nil
        #else
        false
        #endif
    }

    @ViewBuilder
    private var savedDraftsWorkspace: some View {
        #if os(macOS)
        SavedDraftsWorkspace(
            // The drawer's scope, as its counts are.
            accounts: accountSetup.accounts.filter { currentAccountScope.accountID == nil || $0.id == currentAccountScope.accountID },
            notSentOnly: savedDraftsFilter.notSentOnly,
            actions: session.localDrafts,
            sendProblems: { session.draftSendProblems($0) },
            sendChanges: session.draftSendChanges,
            openDraft: { presentCompose(.restore($0)) },
            offersSendNow: { session.offersSendNow($0, problem: $1) },
            sendNow: { session.sendDraftNow($0) },
            openComposer: { presentCompose(.new) },
            draftsChanged: reloadNotSentCount
        )
        #endif
    }

    @ViewBuilder
    private func mailWorkArea(viewModel: InboxViewModel) -> some View {
        switch mailbox.selectedDestination.workAreaKind {
        case .calendar:
            calendarWorkspace
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        case .settings:
            SettingsWorkspace(
                selection: $selectedSettingsDestination,
                accountSetup: accountSetup,
                deviceAccount: deviceAccount,
                nodeSettings: nodeSettings,
                aiProviderSettings: aiProviderSettings,
                translationSettings: translationSettings,
                aiIndexStatus: viewModel.aiIndexStatus,
                auditLog: auditLog,
                mailRules: mailRules,
                mailLabels: mailLabels,
                mailTemplates: mailTemplates,
                maintenance: mailMaintenance,
                inboxSplits: splitsModel
            )
            .environment(\.plainpostCalendarAuthority, calendarAuthority)
        case .aiIndexStatus:
            AIIndexStatusWorkspace(status: viewModel.aiIndexStatus)
        case .scheduledMail:
            scheduledMailWorkArea
        case .approvalQueue:
            #if os(macOS)
            approvalsWorkspace
            #else
            EmptyView()
            #endif
        case .mailbox:
            if mailbox.selectedDestination.showsThreadReader {
                let thread = viewModel.thread(for: mailbox.selectedDestination)
                #if os(macOS)
                ThreadInvitationReaderHost(session: session, authority: calendarAuthority, availability: calendarProbe.availability) { invitations in
                    threadReader(thread: thread, invitations: invitations, viewModel: viewModel)
                }
                #else
                threadReader(thread: thread, invitations: nil, viewModel: viewModel)
                #endif
            } else {
                #if os(macOS)
                if mailbox.selectedDestination == .drafts {
                    savedDraftsWorkspace
                } else {
                    MailboxDestinationWorkspace(
                        destination: mailbox.selectedDestination,
                        openComposer: { presentCompose(.new) }
                    )
                }
                #else
                MailboxDestinationWorkspace(
                    destination: mailbox.selectedDestination,
                    openComposer: { presentCompose(.new) }
                )
                #endif
            }
        }
    }

    private func threadReader(
        thread: ThreadDetailModel,
        invitations: ThreadInvitationViewModel?,
        viewModel: InboxViewModel
    ) -> some View {
        #if os(macOS)
        VStack(spacing: 0) {
            if !thread.messages.isEmpty {
                summarizedConversationHeader(thread: thread, in: viewModel)
            }
            threadReaderWorkspace(thread: thread, invitations: invitations, showsSubjectHeader: false)
                // The header sits above the scroll view, not over it: no edge band under it.
                .scrollEdgeEffectHidden(true, for: .top)
        }
        // One surface up to the window's top edge, Back and the actions on the traffic lights'
        // row, as the list's header is: list ↔ reader keeps one band, no lighter strip.
        .background(PlainpostTokens.Palette.canvas)
        .mailTitleBarBand()
        #else
        threadReaderWorkspace(thread: thread, invitations: invitations, showsSubjectHeader: true)
        #endif
    }

    #if os(macOS)
    /// The reader's header with its summary line, loaded for each conversation and message set.
    @ViewBuilder
    private func summarizedConversationHeader(thread: ThreadDetailModel, in viewModel: InboxViewModel) -> some View {
        if let model = session.threadSummaries {
            let latest = thread.messages.last?.id
            let context = latest.flatMap { Self.askMailContext(selectedMessageID: $0, thread: thread) }
            // The line observes the model itself, so the root doesn't redraw with it.
            conversationHeader(thread: thread, in: viewModel, summaries: model)
            .task(id: ThreadSummaryLoadKey(
                conversationKey: context?.conversationKey, messageIDs: thread.messages.map(\.id),
                providerID: aiProviderSettings.selectedProviderID, settingIsOn: showsSummaryLine,
                languageID: translationSettings.selectedLanguageID
            )) {
                guard let latest, let context else {
                    model.clear()
                    return
                }
                await model.load(
                    threadKey: context.conversationKey,
                    threadID: thread.messages.last?.sourceThreadID,
                    latestMessageID: MessageID(latest)
                )
            }
        } else {
            conversationHeader(thread: thread, in: viewModel, summaries: nil)
        }
    }

    /// The reader's header: the subject and icon actions that used to sit in the window toolbar.
    /// A hidden button keeps ⌘R replying; the visible Reply sits in More.
    @ViewBuilder
    private func conversationHeader(
        thread: ThreadDetailModel, in viewModel: InboxViewModel, summaries: ThreadSummaryModel?
    ) -> some View {
        let messageID = actionableMessageID(in: viewModel)
        let row = messageID.flatMap { id in
            viewModel.rows(for: mailbox.selectedDestination).first { $0.id == id }
        }
        let canReply = SourceVerifiedReplyTarget.recipient(
            selectedMessageID: messageID,
            thread: thread
        ) != nil
        let replyControls = ReplyMenuState(
            allowsMutations: session.allowsMailboxMutations(),
            hasThread: true,
            aiReplyAvailable: session.conversationAI.draftAvailability(readOnlyReason: nil).isAvailable,
            aiReplySourceMessageID: compose.aiReplySourceMessageID(in: thread)
        )
        let offersReplyAll = session.offersReplyAll(toMessageID: messageID, in: thread)
        let pending = messageID.map { inboxMailActions.isPending(messageID: $0) } ?? false
        let muteMenu = messageID.map(muteState(forMessageID:))
        let offersUnsubscribe = messageID.flatMap(unsubscribeSender(forMessageID:)) != nil
        let context = messageID.map { readerActionContext($0, in: viewModel) }
        let canAct = { (action: MailTriageAction) in
            messageID.map { session.conversationActionCanAct(action, messageID: $0, shownIn: mailbox.selectedFolder?.path) } ?? false
        }
        let bar = context.map { ConversationActionBar.items(actionLayout.layout.bar, in: $0, isEnabled: canAct) } ?? []
        let overflow = context.map { ConversationActionBar.items(actionLayout.layout.overflow, in: $0, isEnabled: canAct) } ?? []
        let senderSplitMoves: SenderSplitMoves? = messageID.flatMap(splitSender(forMessageID:)).map {
            SenderSplitMoves(tabs: splitsModel.tabs, current: splitsModel.override(for: $0))
        }
        let moreState = messageID.flatMap { id in
            context.map { _ in
                MacConversationMoreMenuState(
                    messageID: id,
                    canReply: canReply,
                    offersReplyAll: offersReplyAll,
                    showsDraftReplyWithAI: replyControls.showsDraftReplyWithAI,
                    allowsDraftReplyWithAI: replyControls.allowsDraftReplyWithAI,
                    overflow: overflow,
                    senderIsMuted: muteMenu?.sender != nil ? muteMenu?.senderIsMuted : nil,
                    offersUnsubscribe: offersUnsubscribe,
                    senderSplitMoves: senderSplitMoves
                )
            }
        }
        ConversationHeader(
            subject: thread.subject,
            categoryBadge: thread.categoryLabel.isEmpty ? nil : MailCategoryBadge(label: thread.categoryLabel),
            participants: ConversationParticipantsLine.text(messages: thread.messages, ownAddresses: session.menuOwnAddresses),
            bar: bar,
            showsMore: messageID != nil,
            actionsDisabled: pending,
            summaries: summaries,
            conversationAI: session.conversationAI,
            openSummary: openSummaryInAsk,
            back: { mailbox.returnToList() },
            stepper: ConversationStepper(
                previous: adjacentConversation(.previous) != nil ? { openAdjacentConversation(.previous) } : nil,
                next: adjacentConversation(.next) != nil ? { openAdjacentConversation(.next) } : nil,
                position: mailbox.selectedMessageID.flatMap {
                    ConversationPosition(messageID: $0, in: mailbox.scrollRuntime.orderedMessageIDs)
                }
            ),
            moreMenuState: moreState,
            moreMenu: {
                MacConversationMoreMenuContent(
                    state: moreState,
                    reply: { id in presentReply(to: id, in: thread) },
                    replyAll: { id in presentCompose(.replyAll(messageID: id)) },
                    forward: { id in presentCompose(.forward(messageID: id)) },
                    newEvent: { id in beginEventFromConversation(id) },
                    draftReplyWithAI: { id in presentCompose(.replyDraftingWithAI(messageID: id)) },
                    performAction: { action, id in performReaderAction(action, on: id, in: viewModel) },
                    toggleMuteSender: { id in toggleMuteSender(id) },
                    beginUnsubscribe: { id in beginUnsubscribe(id) },
                    moveSenderToSplit: { id, target in moveSender(forMessageID: id, to: target) },
                    customizeActions: { openSettingsSection(.inbox) }
                )
            },
            stateLine: {
                if let messageID {
                    ConversationStateLine(
                        session: session, messageID: messageID, shownIn: mailbox.selectedFolder?.path,
                        labelTitles: row?.labelTitles,
                        actions: readerStateActions(messageID)
                    )
                }
            },
            perform: { action in
                if let messageID { performReaderAction(action, on: messageID, in: viewModel) }
            }
        )
        .background {
            Button("Reply") { presentReply(to: messageID, in: thread) }
                .keyboardShortcut("r", modifiers: .command)
                .disabled(messageID == nil || !canReply)
                .opacity(0)
                .allowsHitTesting(false)
                .accessibilityHidden(true)
        }
    }

    /// The open conversation as the header's actions resolve on it (`conversationActionContext`,
    /// the iPhone's too). Its read state as U reads it, so the title says what the key does.
    private func readerActionContext(_ messageID: String, in viewModel: InboxViewModel) -> MailActionContext {
        let row = viewModel.rows(for: mailbox.selectedDestination).first { $0.id == messageID }
        return session.conversationActionContext(
            messageID: messageID, shownIn: mailbox.selectedFolder?.path, listRole: mailbox.selectedFolder?.role,
            isUnread: row?.isUnread ?? session.messageSummary(messageID).map { !$0.isSeen } ?? false,
            isFlagged: row?.isFlagged ?? session.isMessageFlagged(messageID),
            trashOffersDeletePermanently: false
        )
    }

    /// The header's (and ⋯'s) action on the open conversation: the key's own path (E, ⇧E, H, S,
    /// U, ⌫, !, L, V, ⇧M), so a click and a key do the same.
    private func performReaderAction(_ action: MailTriageAction, on messageID: String, in viewModel: InboxViewModel) {
        let resolved = action.resolve(in: readerActionContext(messageID, in: viewModel))
        performConversationCommand(.reader(action, resolvedTitle: resolved?.title), on: messageID, inReader: true)
    }

    /// What the state line's chips do on the Mac: Remind Me's popover, the Move and Labels
    /// palettes, Unmute.
    private func readerStateActions(_ messageID: String) -> ConversationStateActions {
        ConversationStateActions(
            changeReminder: { performConversationCommand(.remind, on: messageID, inReader: true) },
            removeReminder: { session.removeConversationReminder(messageID: messageID) },
            move: { performConversationCommand(.move, on: messageID, inReader: true) },
            labels: { performConversationCommand(.label, on: messageID, inReader: true) },
            unmute: { if session.threadMuteRule(forMessageID: messageID) != nil { toggleMute(messageID) } }
        )
    }
    #endif

    private func threadReaderWorkspace(
        thread: ThreadDetailModel,
        invitations: ThreadInvitationViewModel?,
        showsSubjectHeader: Bool
    ) -> some View {
        ThreadReaderWorkspace(
            thread: thread,
            translation: threadTranslation,
            translationLanguage: translationSettings.selectedOption,
            translationProviderID: translationProviderIdentity.providerID,
            translationModelID: translationProviderIdentity.modelID,
            openComposer: { presentReply(to: mailbox.selectedMessageID, in: thread) },
            openAttachment: { attachment in await openAttachment(attachment) },
            selectedMessageID: mailbox.selectedMessageID,
            mailActions: inboxMailActions,
            dismissReader: mailbox.returnToList,
            performMessageAction: { messageActions.perform($0, messageID: $1, scope: readerActionScope) },
            invitations: invitations,
            showInCalendar: { selection, messageID in
                #if os(macOS)
                calendarReturn = ThreadCalendarReturn(selection: selection, destination: mailbox.selectedDestination, messageID: messageID)
                invitationScrollMessageID = nil
                mailbox.selectedDestination = .calendar
                #endif
            },
            invitationScrollMessageID: invitationScrollMessageID,
            messageMenu: MessageMenuProvider(
                entries: { message in session.messageMenuEntries(for: message, shownIn: readerShownIn(message)) },
                perform: { action, message in
                    session.performMenuAction(
                        action, on: message, shownIn: readerShownIn(message),
                        host: MessageMenuHost(compose: { presentCompose($0) }, showDetails: { messageDetails = $0 })
                    )
                }
            ),
            ownAddresses: session.menuOwnAddresses,
            messageStep: readerMessageStep,
            inlineComposer: inlineComposerSlot(for: thread),
            showsSubjectHeader: showsSubjectHeader,
            replyPill: replyPillSlot(for: thread)
        )
        #if os(macOS)
        // A header's name, avatar or People row: that person's card in the Contact pane.
        .environment(\.messagePeopleActions, MessagePeopleActions(showContact: { showContactPane(for: $0) }))
        // Someone picked there shows only while their conversation stays open.
        .onChange(of: contextMessageID) { _, messageID in
            if pickedContact?.contextMessageID != messageID { pickedContact = nil }
        }
        .onDisappear { pickedContact = nil }
        #endif
        .sheet(item: $messageDetails) { MessageDetailsSheet(details: $0) }
        .modifier(ThreadDraftOfferRefresh(compose: compose, markers: session.replyDrafts, thread: thread))
    }

    /// The Mac's "Reply to …" pill under the thread: a click opens what ↩ opens (the reply, to
    /// everyone when the message went to several people). With a draft in the conversation the
    /// pill shows it ("Draft  Guten Tag…") and a click continues it, as the iPhone's does.
    /// Nil on iPhone and iPad.
    private func replyPillSlot(for thread: ThreadDetailModel) -> ReplyPillSlot? {
        #if os(macOS)
        if let offer = compose.draftOffer(in: thread), offer.isSaved {
            return ReplyPillSlot(
                content: ReplyPillModel.content(recipientName: nil, replyGoesToAll: false, draft: offer),
                open: { continueDraft(offer, in: thread) }
            )
        }
        guard let messageID = mailbox.selectedMessageID,
              let message = thread.messages.first(where: { $0.id == messageID }),
              SourceVerifiedReplyTarget.recipient(selectedMessageID: messageID, thread: thread) != nil
        else { return nil }
        return ReplyPillSlot(
            title: ReplyPillModel.title(
                recipientName: ReplyPillModel.recipientName(for: message),
                replyGoesToAll: session.offersReplyAll(toMessageID: messageID, in: thread)
            ),
            open: { composeFromReader(.replyAll, messageID: messageID) }
        )
        #else
        return nil
        #endif
    }

    /// The Mac's inline reply for `thread`: the open reply under its message, or Continue Draft
    /// where the conversation's draft (set aside here, saved in Drafts, or on the server) would
    /// open. Nil elsewhere, and on iPhone and iPad.
    private func inlineComposerSlot(for thread: ThreadDetailModel) -> InlineComposerSlot? {
        #if os(macOS)
        let key = ComposeCoordinator.threadKey(for: thread)
        let parked = key.flatMap { compose.parkedDrafts[$0] }
        let parkedRow = key.flatMap { key in
            parked.map { parked in
                ContinueDraftRow(
                    offer: .parked(parked, threadKey: key),
                    continueDraft: { Task { await compose.continueParkedDraft(threadKey: key) } },
                    discard: parked.isSaved ? nil : { compose.forgetParkedDraft(threadKey: key) }
                )
            }
        }
        if compose.isPresented, let anchor = compose.inlineAnchorMessageID, compose.inlineThreadKey == key {
            return InlineComposerSlot(anchorMessageID: anchor, content: AnyView(
                VStack(spacing: 8) {
                    // A reply set aside unsaved isn't dropped by the new one: it's offered here.
                    if let parkedRow { parkedRow }
                    MacInlineComposer(
                        composer: composer,
                        aiMenu: session.composeAIMenu,
                        suggestions: session.recipientSuggestions,
                        close: { compose.isPresented = false },
                        popOut: popOutInlineReply,
                        discard: { Task { await compose.discardWithUndo() } },
                        takesAIDraftOnOpen: { compose.takeAIDraftOnOpen() },
                        doneOriginWindowID: mailboxWindowID,
                        replyModes: compose.replyModeControls(offersReplyAll: { session.offersReplyAll(toMessageID: $0, in: thread) })
                    )
                }
                .alert("This account was removed", isPresented: Binding(
                    get: { compose.asksToDiscardRemovedAccountDraft },
                    set: { if !$0 { compose.asksToDiscardRemovedAccountDraft = false } }
                )) {
                    Button("Discard Draft", role: .destructive) { compose.discardRemovedAccountDraft() }
                    Button("Keep", role: .cancel) {}
                } message: {
                    Text("This draft can't be sent from an account that's no longer on this device.")
                }
            ))
        }
        // A saved draft (set aside, in Drafts, or on the server) shows in the reply pill; only a reply
        // whose save failed keeps its row here, for Discard.
        if let parked, !parked.isSaved, let parkedRow {
            return InlineComposerSlot(anchorMessageID: parked.anchorMessageID, content: AnyView(parkedRow))
        }
        let placement = compose.autoDraftPlacement(in: thread)
        if let card = session.autoDraftCard, let last = placement.lastMessageID,
           placement.showsCard(draftMessageID: autoDraftMessageID) {
            return InlineComposerSlot(anchorMessageID: last, content: AnyView(
                AutoDraftCard(model: card, placement: placement, edit: { openAutoDraft(in: thread, replyAll: false) })
            ))
        }
        #endif
        return nil
    }

    #if os(macOS)
    /// Continue Draft: the draft opens inline (a window where replies open in windows).
    private func continueDraft(_ offer: ComposeCoordinator.DraftOffer, in thread: ThreadDetailModel) {
        Task {
            if case let .window(request) = await compose.continueDraft(offer, in: thread) { openWindow(value: request) }
        }
    }

    /// ⌥⌘↩: the inline reply moves into a window, on the same draft.
    private func popOutInlineReply() {
        Task {
            if let request = await compose.popOutInlineDraft() {
                openWindow(value: request)
            }
        }
    }
    #endif

    /// The selected message is shown from the open folder; another message of the thread is
    /// filed where it is, which the session looks up.
    private func readerShownIn(_ message: ThreadMessageModel) -> String? {
        message.id == mailbox.selectedMessageID ? mailbox.selectedFolder?.path : nil
    }

    /// Back to thread restores the mailbox destination; the retained reader
    /// route and list scroll context come from mailbox navigation, and the
    /// reader scrolls back to the invitation's message.
    private func returnToThread(_ context: ThreadCalendarReturn) {
        invitationScrollMessageID = context.messageID
        calendarReturn = nil
        mailbox.selectedDestination = context.destination
        #if os(macOS)
        // The thread was read in a folder, Starred or Done: put it back, so an account scope stays.
        switch railMailSelection {
        case .folder(let folder) where context.destination == .allInboxes:
            mailbox.restoreRowsSource(.folder(folder))
        case .starred(let accountID) where context.destination == .allInboxes:
            mailbox.restoreRowsSource(.starred(accountID))
        case .done(let accountID) where context.destination == .allInboxes:
            mailbox.restoreRowsSource(.done(accountID))
        case .muted(let accountID) where context.destination == .allInboxes:
            mailbox.restoreRowsSource(.muted(accountID))
        case .label(let id) where context.destination == .allInboxes:
            mailbox.restoreRowsSource(.label(id, currentAccountScope.accountID))
        default:
            break
        }
        #endif
    }

    private func selectedMessageIsFlagged(in viewModel: InboxViewModel) -> Bool {
        guard let selectedMessageID = mailbox.selectedMessageID else { return false }
        return viewModel.classicRows.first(where: { $0.id == selectedMessageID })?.isFlagged
            ?? session.isMessageFlagged(selectedMessageID)
    }

    private func flagButton(actionableMessageID: String, in viewModel: InboxViewModel) -> some View {
        let flagged = selectedMessageIsFlagged(in: viewModel)
        return Button(flagged ? "Unstar" : "Star", systemImage: flagged ? "star.slash" : "star") {
            messageActions.perform(flagged ? .unflag : .flag, messageID: actionableMessageID)
        }
        .help(flagged ? "Unstar" : "Star")
        .disabled(inboxMailActions.isPending(messageID: actionableMessageID))
        .accessibilityIdentifier("mailbox.reader.flag")
    }

    /// Move to: the message's own account's folders.
    private func moveMenu(actionableMessageID: String) -> some View {
        let folders = moveFolders(forMessageID: actionableMessageID)
        return Menu("Move to", systemImage: "folder") {
            moveMenuItems(actionableMessageID: actionableMessageID)
        }
        .help("Move to a folder")
        .disabled(folders.isEmpty || inboxMailActions.isPending(messageID: actionableMessageID))
        .accessibilityIdentifier("mailbox.reader.move")
    }

    /// The move palette's pick: one conversation, or every selected one with one Undo.
    private func move(_ request: MovePaletteRequest, to folder: MailFolderRef) {
        #if os(macOS)
        if request.messageIDs.count > 1 {
            performBatch(.move(to: folder.path), on: request.messageIDs, scope: listActionScope, folderName: folder.name)
            return
        }
        #endif
        if let messageID = request.messageIDs.first {
            messageActions.perform(.move(to: folder.path), messageID: messageID, shownIn: mailbox.selectedFolder?.path, scope: actionScope(of: messageID))
        }
    }

    /// The split Inbox's empty list: skeleton rows while the first sync of an account in the
    /// scope runs, blank while the read is out, else "You're all done"; other lists keep their
    /// own empty states.
    private var inboxListPlaceholder: MailListInboxPlaceholder? {
        MailListInboxPlaceholder.resolve(
            showsSplitTabs: mailbox.showsSplitTabs,
            splitTitle: splitsModel.title(of: mailbox.selectedSplitID) ?? InboxSplitsModel.importantTitle,
            isFirstSync: activity.activities.contains { $0.isFirstSync && session.inboxScopeIncludes($0.accountID) },
            isLoading: isListLoading
        )
    }

    /// The list is still reading its rows: what it reports then says nothing about rows that
    /// left, so the selection keeps them.
    private var isListLoading: Bool {
        mailbox.selectedRowsSource != nil ? !folderRows.isLoaded : !inboxSnapshot.hasRefreshed
    }

    /// The Mac list's ⌘-click and ⇧-click; the iPad list has no bulk selection.
    private var listSelectRow: ((String, Bool) -> Void)? {
        #if os(macOS)
        { selectListRow($0, extending: $1) }
        #else
        nil
        #endif
    }

    private func moveFolders(forMessageID messageID: String) -> [MailFolderRef] {
        session.moveDestinations(forMessageID: messageID, excluding: mailbox.selectedFolder?.path ?? (mailbox.showsStarred || mailbox.showsDone || mailbox.showsMuted || mailbox.shownLabelID != nil ? session.menuMailboxPath(of: messageID, shownIn: nil) : "INBOX"))
    }

    /// The folders a message can move to, as menu buttons.
    @ViewBuilder
    private func moveMenuItems(actionableMessageID: String) -> some View {
        ForEach(moveFolders(forMessageID: actionableMessageID), id: \.path) { folder in
            Button(folder.name, systemImage: MailboxFolder.systemImage(for: folder.role)) {
                messageActions.perform(.move(to: folder.path), messageID: actionableMessageID,
                                       shownIn: mailbox.selectedFolder?.path, scope: readerActionScope)
            }
        }
    }

    private func selectedMessageIsUnread(in viewModel: InboxViewModel) -> Bool {
        guard let selectedMessageID = mailbox.selectedMessageID else {
            return false
        }
        return viewModel.classicRows.first(where: { $0.id == selectedMessageID })?.isUnread ?? false
    }

    private var translationProviderIdentity: (providerID: String, modelID: String) {
        Self.translationProviderIdentity(
            providerID: aiProviderSettings.selectedProviderID
        )
    }

    static func applyAIProviderChange(
        providerID: String,
        aiAssistant: ThreadAIAssistantViewModel,
        askMail: AskMailViewModel,
        threadTranslation: ThreadTranslationViewModel,
        configureAIAssistant: (ThreadAIAssistantViewModel, String) -> Void,
        configureAskMail: (AskMailViewModel, String) -> Void,
        configureThreadTranslation: (ThreadTranslationViewModel, String) -> Void
    ) {
        configureAIAssistant(aiAssistant, providerID)
        configureAskMail(askMail, providerID)
        configureThreadTranslation(threadTranslation, providerID)
    }

    static func applyTranslationLanguageChange(
        threadTranslation: ThreadTranslationViewModel
    ) {
        threadTranslation.configurationDidChange()
    }

    static func translationProviderIdentity(
        providerID: String
    ) -> (providerID: String, modelID: String) {
        let resolvedProviderID = AIProviderSelection.resolvedProviderID(providerID)
        let provider = (
            try? LocalAIProviderResolver.resolve(
                LocalAIProviderSelection(providerID: resolvedProviderID)
            )
        ) ?? DisabledAIProvider()
        return (provider.id, provider.chatModelID)
    }

    /// The message the actions act on: the selected one while the mailbox lists it, or while
    /// the reader shows its conversation (a sender moved to another split leaves the list, not
    /// the reader).
    static func actionableMessageID(
        in viewModel: InboxViewModel,
        selectedDestination: PlainpostDestination,
        selectedMessageID: String?,
        readerIsOpen: Bool
    ) -> String? {
        guard selectedDestination.workAreaKind == .mailbox, let selectedMessageID else { return nil }
        let isListed = viewModel.rows(for: selectedDestination).contains { $0.id == selectedMessageID }
        let isShown = readerIsOpen
            && viewModel.thread(for: selectedDestination).messages.contains { $0.id == selectedMessageID }
        return isListed || isShown ? selectedMessageID : nil
    }

    private func actionableMessageID(in viewModel: InboxViewModel) -> String? {
        Self.actionableMessageID(
            in: viewModel,
            selectedDestination: mailbox.selectedDestination,
            selectedMessageID: mailbox.selectedMessageID,
            readerIsOpen: mailbox.openedMessageID != nil
        )
    }

    /// Asks the compose coordinator for `request` and opens a composer window when it answers one.
    private func presentCompose(_ request: ComposeRequest) {
        Task {
            await openCompose(request)
        }
    }

    /// `presentCompose` for callers already in a task, so nothing can change between their
    /// checks and the request.
    private func openCompose(_ request: ComposeRequest) async {
        if case let .window(windowRequest) = await compose.request(request) {
            openWindow(value: windowRequest)
        }
    }

    /// Replies to the selected message in `thread`, or to its last message.
    /// R, ↩ or Edit on the card: the reply, prefilled with the chosen alternative.
    private func openAutoDraft(in thread: ThreadDetailModel, replyAll: Bool) {
        guard let card = session.autoDraftCard, let messageID = thread.messages.last?.id,
              let recipient = SourceVerifiedReplyTarget.recipient(selectedMessageID: messageID, thread: thread) else { return }
        Task {
            try? await card.edit { body in
                let request: ComposeRequest = replyAll
                    ? .aiDraftReplyAll(messageID: messageID, bodyMarkdown: body)
                    : .aiDraftReply(messageID: messageID, bodyMarkdown: body, recipient: recipient)
                switch await compose.request(request) {
                case .none: return false
                case let .window(windowRequest):
                    openWindow(value: windowRequest)
                    return true
                default: return true
                }
            }
        }
    }

    private func presentReply(to selectedMessageID: String?, in thread: ThreadDetailModel) {
        guard let sourceMessageID = ComposeCoordinator.replySourceMessageID(
            selectedMessageID: selectedMessageID,
            in: thread
        ) else { return }
        presentCompose(.reply(messageID: sourceMessageID))
    }

    nonisolated static func summaryContext(
        selectedMessageID: String?,
        thread: ThreadDetailModel
    ) -> EmailSummaryContext? {
        guard let selectedMessageID,
              thread.messages.contains(where: { $0.id == selectedMessageID })
        else {
            return nil
        }
        // Full message bodies can be hundreds of kilobytes. IDs, body sizes,
        // and short edge samples invalidate the thread cache without copying
        // every complete body on the main actor whenever selection changes.
        let fingerprint = ([thread.subject] + thread.messages.flatMap { threadMessage in
            let body = threadMessage.safeBodyText
            return [
                threadMessage.id,
                threadMessage.sender,
                String(body.utf8.count),
                String(body.prefix(160)),
                String(body.suffix(160))
            ]
        })
            .joined(separator: "\u{1F}")
        return EmailSummaryContext(
            messageID: MessageID(selectedMessageID),
            contentFingerprint: fingerprint
        )
    }

    private func askMailContext(viewModel: InboxViewModel) -> AskMailActiveContext? {
        guard let selectedMessageID = mailbox.selectedMessageID else { return nil }
        return Self.askMailContext(selectedMessageID: selectedMessageID, thread: viewModel.selectedThread)
    }

    /// What Ask Mail sees: the open conversation, else the mail list on screen.
    private func agentScreenContext(viewModel: InboxViewModel) -> AgentScope? {
        // The calendar, Agent Approvals and Settings are no mail list and no conversation: all
        // mail (Approvals kept the last conversation's chip, "Ask about this conversation").
        if [.calendar, .approvalQueue, .settings, .aiIndexStatus].contains(mailbox.selectedDestination.workAreaKind) { return nil }
        let conversation = conversationAIContext(viewModel: viewModel)
        let isReading = if case .reader = mailbox.mailboxNavigation.route { true } else { false }
        switch Self.askMailScope(isReading: isReading, hasConversation: conversation != nil, hasShownList: session.agentChat.shownList != nil) {
        case .conversation: if let conversation { return AgentChatModel.scope(for: conversation) }
        // Ask Mail's messages in the mail list are the list on screen.
        case .shownList: if let shown = session.agentChat.shownList { return MailAgentScreenContext.shownList(shown) }
        case .list: break
        }
        let destination = mailbox.selectedDestination
        let rows = viewModel.rows(for: destination)
        // The split tab the list shows, by its title.
        let split = mailbox.showsSplitTabs ? splitsModel.title(of: mailbox.selectedSplitID) ?? "" : ""
        return MailAgentScreenContext.list(
            parts: [destination.title, mailbox.selectedFolder?.name ?? (mailbox.showsStarred ? "Starred" : mailbox.showsDone ? PlainpostDestination.archive.title : mailbox.showsMuted ? "Muted" : shownLabelTitle ?? ""), split], rows: rows
        )
    }

    /// What Ask Mail's scope comes from: the conversation being read, else Ask Mail's own list
    /// in the mail list (even with a message still selected from it), else a selected
    /// conversation, else the folder's list.
    enum AskMailScope: Equatable { case conversation, shownList, list }

    static func askMailScope(isReading: Bool, hasConversation: Bool, hasShownList: Bool) -> AskMailScope {
        if hasConversation, isReading || !hasShownList { return .conversation }
        return hasShownList ? .shownList : .list
    }

    /// Whether Ask Mail follows the list on screen: not while the list shows a change's
    /// messages for review, or the scope change would stop the turn whose card waits.
    static func followsAgentScreenContext(isReviewing: Bool) -> Bool { !isReviewing }

    /// Whether a mailbox or folder change declines the change under review: any the user
    /// chooses does, from the list or the reader; the review's own (where it began, where a
    /// reviewed message opened) don't.
    static func navigationCancelsReview(isReviewing: Bool, now: AskMailReviewReturn, expected: [AskMailReviewReturn]) -> Bool {
        isReviewing && !expected.contains(now)
    }

    /// How the screen changes when a review begins in `workArea`, so its list shows.
    static func askMailReviewSwitch(workArea: PlainpostWorkAreaKind, isReading: Bool) -> AskMailReviewSwitch {
        workArea == .mailbox
            ? AskMailReviewSwitch(destination: nil, returnsToList: isReading)
            : AskMailReviewSwitch(destination: .allInboxes, returnsToList: false)
    }

    #if os(macOS)
    private func cancelAskMailReviewOnNavigation() {
        let now = AskMailReviewReturn(destination: mailbox.selectedDestination, rowsSource: mailbox.selectedRowsSource)
        let expected = [askMailReviewReturn, askMailReviewOpened].compactMap(\.self)
        let isShowing = session.agentChat.reviewInList != nil || session.agentChat.shownList != nil
        guard Self.navigationCancelsReview(isReviewing: isShowing, now: now, expected: expected) else { return }
        askMailReviewReturn = nil   // the user chose where to go
        session.agentChat.cancelReview()
        session.agentChat.closeShownList()
    }

    /// Opens a reviewed message where Ask Mail opens its messages, which may be another mailbox.
    private func openAskMailReviewMessage(_ messageID: String) {
        let chat = session.agentChat
        // What the row knows shows at once; the conversation replaces it once loaded.
        if let row = (chat.review?.rows ?? chat.shownList?.rows)?.first(where: { $0.id == messageID }) {
            inboxSnapshot.showProvisionalThread(.provisional(row))
            Task { await inboxSnapshot.loadThread(messageID: messageID) }
        }
        session.showAskMailMessage(messageID, mailboxPath: chat.review?.mailboxPaths[messageID] ?? chat.shownList?.mailboxPaths[messageID] ?? "INBOX")
        askMailReviewOpened = AskMailReviewReturn(destination: mailbox.selectedDestination, rowsSource: mailbox.selectedRowsSource)
    }

    /// A review began: remember where the mail was. It ended: go back there (opening a reviewed
    /// message may have shown another mailbox), and let Ask Mail follow the screen again.
    private func askMailReviewChanged(_ reviewing: Bool, viewModel: InboxViewModel) {
        if reviewing {
            askMailReviewReturn = AskMailReviewReturn(destination: mailbox.selectedDestination, rowsSource: mailbox.selectedRowsSource)
            // The review shows in the mail list: go there from the reader or another work area.
            let isReading = if case .reader = mailbox.mailboxNavigation.route { true } else { false }
            let change = Self.askMailReviewSwitch(workArea: mailbox.selectedDestination.workAreaKind, isReading: isReading)
            if let destination = change.destination { mailbox.setDestination(destination) }
            if change.returnsToList || change.destination != nil, case .reader = mailbox.mailboxNavigation.route { mailbox.returnToList() }
            askMailReviewOpened = AskMailReviewReturn(destination: mailbox.selectedDestination, rowsSource: mailbox.selectedRowsSource)
            return
        }
        askMailReviewOpened = nil
        if let back = askMailReviewReturn {
            askMailReviewReturn = nil
            if back.rowsSource != mailbox.selectedRowsSource || back.destination != mailbox.selectedDestination {
                switch back.rowsSource {
                case let .folder(folder)?: mailbox.openFolder(folder)
                case .starred(let accountID)?: mailbox.openStarred(accountID: accountID)
                case .done(let accountID)?: mailbox.openDone(accountID: accountID)
                case .muted(let accountID)?: mailbox.openMuted(accountID: accountID)
                case let .label(id, accountID)?: mailbox.openLabel(id, accountID: accountID)
                case nil: mailbox.setDestination(back.destination)
                }
            }
            if case .reader = mailbox.mailboxNavigation.route { mailbox.returnToList() }
        }
        session.agentChat.followSelection(agentScreenContext(viewModel: viewModel))
    }
    #endif

    /// The open conversation, for the ✦ pane. It follows the selection.
    private func conversationAIContext(viewModel: InboxViewModel) -> ConversationAIContext? {
        guard let selectedMessageID = mailbox.selectedMessageID else { return nil }
        let thread = viewModel.selectedThread
        return ConversationAIContext.make(
            selectedMessageID: selectedMessageID, thread: thread, replyMessageID: compose.aiReplySourceMessageID(in: thread)
        )
    }

    /// Open AI settings from a chat: shows AI in the window's Settings.
    private func openAISettingsInWindow() {
        selectedSettingsDestination = .section(.ai)
        mailbox.selectedDestination = .settings
    }

    /// The labels for "Auto Labels ✦": the AI gives them, so with AI off there's no section.
    private var drawerAutoLabels: [MailLabelDefinition] {
        AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore()) ? [] : splitsModel.labels()
    }

    /// The mail list's title (`MailDrawerModel.listTitle`).
    private var shownListTitle: String {
        MailDrawerModel.listTitle(
            destination: mailbox.selectedDestination,
            folderName: mailbox.selectedFolder?.name,
            showsStarred: mailbox.showsStarred,
            showsDone: mailbox.showsDone,
            showsMuted: mailbox.showsMuted,
            labelTitle: shownLabelTitle
        )
    }

    /// The title of the label the mail list shows.
    private var shownLabelTitle: String? {
        mailbox.shownLabelID.flatMap { id in splitsModel.labels().first { $0.id == id }?.title }
    }

    private static let labelListEmptyState = MailboxUtilityState(
        summary: "Mail with this label shows here.",
        title: "No mail with this label",
        detail: "Plainpost adds this label as new mail arrives.",
        symbol: "tag",
        actionTitle: nil
    )

    #if os(macOS)
    /// G L: ⌘K on Go to label, or why there's nowhere to go.
    private func openLabelPicker(scope: MailAccountScope) {
        let labels = drawerAutoLabels.filter { $0.isSmartInboxEnabled && (scope.accountID.map($0.scope.includes) ?? true) }
        if let notice = CommandRegistry.labelPickerNotice(
            aiOff: AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore()), hasLabels: !labels.isEmpty
        ) {
            session.toastFeed.say(notice, identifier: "mailbox.goToLabelNotice")
        } else {
            commandSurfaces.openGlobalCommandCenter(query: CommandRegistry.labelPickerQuery)
        }
    }

    /// I, or a click on the line under the subject: the full summary in Ask. The chat is
    /// attached and on the open conversation before it's asked, as the panel may just be opening.
    private func openSummaryInAsk() {
        openAskPanel()
        session.attachAgentChat()
        session.agentChat.followSelection(agentScreenContext(viewModel: listViewModel))
        session.agentChat.askForSummary()
    }

    /// ⌘⇧J: Ask in a new chat, wherever the panel was.
    private func startNewAskChat() {
        openAskPanel()
        session.attachAgentChat()
        session.agentChat.newChat()
    }
    #endif

    /// Opens the right panel on Ask Mail.
    private func openAskPanel() {
        let opened = MailRightPanelModel.openAsk()
        inspectorSlot = .askMail
        #if os(macOS)
        rightPanelSlot = opened.slot
        #endif
        isAIInspectorPresented = opened.isOpen
    }

    private func toggleInspector(_ requested: MailInspectorSlot) {
        let next = MailInspectorSlot.toggled(requested, isPresented: isAIInspectorPresented, current: inspectorSlot)
        inspectorSlot = next.slot
        isAIInspectorPresented = next.isPresented
    }

    #if os(iOS)
    /// The message the reader shows, while ✦ can open over it; nil without a reader.
    private func conversationAIReaderMessageID(in viewModel: InboxViewModel) -> String? {
        guard case .reader = mailbox.mailboxNavigation.route else { return nil }
        return actionableMessageID(in: viewModel)
    }

    private var conversationAIPopover: some View {
        AgentChatView(model: session.conversationChat, close: { conversationAIPopoverState.close() })
            .frame(width: 380, height: 540)
            .onAppear {
                session.attachAgentChat()
                // A draft opened in Compose closes the popover first: Compose can't open over it.
                session.routeAgentDrafts(to: Self.conversationAIPopoverRouteID, closeConversationAIPopoverThenCompose)
                session.conversationChat.openSettings = AgentChatModel.settingsAction(
                    closeChat: { conversationAIPopoverState.close() }, openSettings: openAISettingsInWindow
                )
            }
    }

    #endif

    /// Names the ✦ popover's draft route on the session.
    private static let conversationAIPopoverRouteID = "conversation-ai-popover"

    #if os(iOS)
    /// Opens Compose with `request` once the ✦ popover has closed.
    private func closeConversationAIPopoverThenCompose(_ request: ComposeRequest) {
        pendingConversationAICompose = request
        conversationAIPopoverState.close()
    }
    #endif

    /// Ask Mail's scope for the conversation `thread`, with `selectedMessageID` selected: its
    /// conversation key, subject and message IDs. Nil when the thread doesn't hold the message.
    nonisolated static func askMailContext(selectedMessageID: String, thread: ThreadDetailModel) -> AskMailActiveContext? {
        guard let selected = thread.messages.first(where: { $0.id == selectedMessageID }) else { return nil }
        let conversationKey: String
        if let rawThreadID = selected.sourceThreadID?.rawValue {
            conversationKey = rawThreadID.hasPrefix("thr_uid_")
                ? "legacy_subject_\(MailThreading.normalizedSubject(thread.subject))"
                : rawThreadID
        } else {
            conversationKey = "message_\(selectedMessageID)"
        }
        return AskMailActiveContext(
            conversationKey: conversationKey,
            subject: thread.subject,
            messageIDs: thread.messages.map { MessageID($0.id) }
        )
    }

    /// This root's side of the shared session wiring: its alert, its Ask Mail inspector, its
    /// approval selection, and its design-preview and setup gates.
    private var lifecycleHooks: MailSessionLifecycleHooks {
        let diagnostic = $messageOpenDiagnostic
        let inspector = $isAIInspectorPresented
        let slot = $inspectorSlot
        #if os(macOS)
        let rightPanelSlot = $rightPanelSlot
        #endif
        let selectedApprovalRequestID = $selectedApprovalRequestID
        #if os(iOS)
        let isAccountSetupRequired = $isAccountSetupRequired
        let allowsRefreshOnAppear: @MainActor () -> Bool = { designNow == nil && !isAccountSetupRequired.wrappedValue }
        #else
        let allowsRefreshOnAppear: @MainActor () -> Bool = { designNow == nil }
        #endif
        let attachmentArtifact = $attachmentArtifact
        let designNow = designNow
        return MailSessionLifecycleHooks(
            reportFailure: { diagnostic.wrappedValue = $0 },
            presentAskMail: { _ in
                slot.wrappedValue = .askMail
                #if os(macOS)
                rightPanelSlot.wrappedValue = .ask
                #endif
                inspector.wrappedValue = true
            },
            didRefreshApprovals: { [weak approvalQueue] in
                selectedApprovalRequestID.wrappedValue = approvalQueue?.items.first?.id
            },
            allowsSmartInboxRefreshOnAppear: allowsRefreshOnAppear,
            markReadFailed: { message in
                diagnostic.wrappedValue = message
            },
            attachmentEvent: { event in
                switch event.outcome {
                case let .saved(artifact):
                    attachmentArtifact.wrappedValue = artifact
                case let .failed(failure):
                    diagnostic.wrappedValue = failure.line
                }
            }
        )
    }

    /// The thread the reader shows, as compose keys inline replies.
    /// The open conversation's last message: the one an Auto Draft answers.
    private var readerLastMessageID: String? {
        let model = notificationAccountInboxScope?.apply(to: inboxSnapshot.model) ?? inboxSnapshot.model
        return model.thread(for: mailbox.selectedDestination).messages.last?.id
    }

    private var readerThreadKey: String? {
        let model = notificationAccountInboxScope?.apply(to: inboxSnapshot.model) ?? inboxSnapshot.model
        return ComposeCoordinator.threadKey(for: model.thread(for: mailbox.selectedDestination))
    }

    /// The bottom toasts sit above the shortcut hint strip.
    private var toastHintStripClearance: CGFloat {
        #if os(macOS)
        hintStripVisible || showsSelectionBar || hintStripStatus != nil || tutorial.line != nil
            ? PlainpostTokens.Shell.hintStripHeight : 0
        #else
        0
        #endif
    }

    private var isUndoSendPending: Bool {
        if case .pending = undoSendCoordinator.snackbarState { return true }
        return false
    }

    /// Points compose at the thread the reader shows (the notification inbox scope applied),
    /// opens composer windows for the session, and drops that scope when Ask Mail shows a message.
    private func connectCompose() {
        let scope = $notificationAccountInboxScope
        compose.thread = { [weak inboxSnapshot, weak mailbox] in
            guard let inboxSnapshot, let mailbox else { return nil }
            let viewModel = scope.wrappedValue?.apply(to: inboxSnapshot.model)
                ?? inboxSnapshot.model
            return viewModel.thread(for: mailbox.selectedDestination)
        }
        session.openComposerWindow = { [openWindow] in openWindow(value: $0) }
        session.willShowAskMailMessage = { scope.wrappedValue = nil }
    }

    /// Loads the open folder's (or Starred's, Done's, Muted's, a label's) rows; nil loads nothing.
    private func loadSelectedRows() async {
        switch mailbox.selectedRowsSource {
        case let .folder(folder)?:
            // An account's Inbox shows its split tabs under an account scope.
            if let split = mailbox.accountInboxSplit {
                await folderRows.loadInbox(folder, split: split, using: session.loadInboxSplitRows)
            } else {
                await folderRows.load(folder, using: session.loadFolderRows)
            }
        case .starred(let accountID)?: await folderRows.loadStarred(accountID: accountID, using: session.loadStarredRows)
        case .done(let accountID)?: await folderRows.loadDone(accountID: accountID, using: session.loadDoneRows)
        case .muted(let accountID)?: await folderRows.loadMuted(accountID: accountID, using: session.loadMutedRows)
        case let .label(id, accountID)?: await folderRows.loadLabel(id, accountID: accountID, using: session.loadLabelRows)
        case nil: break
        }
    }

    private func refreshSmartInbox(
        using providerID: String,
        mode: PlainpostSmartInboxRunMode
    ) async {
        await session.refreshSmartInbox(using: providerID, mode: mode, locale: currentLocale)
    }

    private func refreshSmartInboxActivity() {
        smartInboxActivityCoordinator.refresh(locale: currentLocale)
    }

}

/// Keeps the account directory loaded while the sidebar shows it, hands its sections to the
/// sidebar, and returns the mail list to All Inboxes when the open folder's account is gone.
private struct AccountDirectorySidebar<Content: View>: View {
    @ObservedObject var directory: MailboxDirectoryModel
    let mailbox: MailboxController
    @ViewBuilder let content: ([MailboxAccountSection]) -> Content

    var body: some View {
        content(directory.sections)
            .onAppear { directory.setVisible(true) }
            .onDisappear { directory.setVisible(false) }
            .onChange(of: directory.sections) { _, sections in
                #if os(macOS)
                // The Mac drawer lists even one account's folders, under its scope.
                mailbox.reconcileFolder(withDirectory: sections, listsSingleAccount: true)
                #else
                mailbox.reconcileFolder(withDirectory: sections)
                #endif
            }
    }
}

extension PlainpostRootView.Inputs {
    /// The inputs of a root over `viewModel`. The iPad's first-run setup opens Settings ›
    /// Accounts while the local account isn't set up; the Mac has onboarding instead.
    init(
        settingsSection initialSettingsSection: PlainpostSettingsSection?,
        destination: PlainpostDestination?,
        approvalFilter: ApprovalQueueFilter = .pending,
        viewModel: InboxViewModel,
        showsAIInspector: Bool = false,
        designNow: Date? = nil,
        calendarAuthority: (any AccountCalendar)? = nil,
        calendarAppDataRoot: URL = PlainpostAppRuntimeConfiguration.defaultDatabaseURL().deletingLastPathComponent(),
        calendarClock: @escaping () -> Date = Date.init,
        notificationAccountInboxTokens: Set<String> = [],
        notificationMessageToken: @escaping (String) -> String? = { NotificationOpaqueIdentities.messageToken(for: $0) },
        notificationInboxScope: @escaping (String) -> PlainpostNotificationInboxScope? = { _ in nil }
    ) {
        self.init()
        #if os(iOS)
        let needsFirstAccount = viewModel.needsFirstAccount
        isAccountSetupRequired = needsFirstAccount
        #else
        let needsFirstAccount = false
        #endif
        settingsSection = Self.settingsSection(
            initial: initialSettingsSection,
            destination: destination,
            needsFirstAccount: needsFirstAccount
        )
        self.approvalFilter = approvalFilter
        self.showsAIInspector = showsAIInspector
        self.designNow = designNow
        self.calendarAuthority = calendarAuthority
        self.calendarAppDataRoot = calendarAppDataRoot
        self.calendarClock = calendarClock
        self.notificationAccountInboxTokens = notificationAccountInboxTokens
        self.notificationMessageToken = notificationMessageToken
        self.notificationInboxScope = notificationInboxScope
    }
}

#if os(macOS)
/// The tour over the mail shell: `sync` runs when the window appears and whenever onboarding's
/// step changes; a composer opening, the wait for mail and the recap card reach the coach.
private struct OnboardingTourDriver: ViewModifier {
    let onboarding: OnboardingModel?
    @ObservedObject var tutorial: TutorialCoach
    let composeIsPresented: Bool
    /// The conversation open in the reader: the ↩ steps follow it.
    let openMessageID: String?
    /// The recap waits for the Command Center the ⌘K step opened to close.
    let paletteOpen: Bool
    let sync: () -> Void

    func body(content: Content) -> some View {
        content
            .modifier(StepObserver(onboarding: onboarding, sync: sync))
            .onChange(of: composeIsPresented) { _, presented in
                if presented { tutorial.didOpenComposer() }
            }
            .onChange(of: openMessageID) { tutorial.readerChanged() }
            .task(id: tutorial.stage) {
                // Waiting for mail: look again until it arrives or the sync ends.
                while tutorial.stage == .waitingForMail, !Task.isCancelled {
                    try? await Task.sleep(for: .seconds(1))
                    tutorial.inboxChanged()
                }
            }
            .overlay {
                if tutorial.stage == .recap, !paletteOpen {
                    ZStack {
                        Color.black.opacity(0.12).ignoresSafeArea()
                        TutorialRecapCard(rows: tutorial.recapRows, getStarted: tutorial.getStarted)
                    }
                    .transition(.opacity)
                }
            }
    }

    private struct StepObserver: ViewModifier {
        let onboarding: OnboardingModel?
        let sync: () -> Void

        func body(content: Content) -> some View {
            if let onboarding {
                content.modifier(Observed(onboarding: onboarding, sync: sync))
            } else {
                content
            }
        }
    }

    private struct Observed: ViewModifier {
        @ObservedObject var onboarding: OnboardingModel
        let sync: () -> Void

        func body(content: Content) -> some View {
            content
                .onAppear(perform: sync)
                .onChange(of: onboarding.step) { _, _ in sync() }
        }
    }
}

/// Onboarding's pages in place of the mail shell while they show. The shell isn't built
/// meanwhile, so its keys and app commands do nothing (Quit, Settings and Close are the
/// system's).
/// The model is the app's, shared by every main window; only the window holding the pages
/// shows them, and another window says setup continues there.
private struct OnboardingGate<Pages: View, Shell: View>: View {
    @ObservedObject var model: OnboardingModel
    @ViewBuilder let pages: () -> Pages
    @ViewBuilder let shell: () -> Shell
    @State private var window = UUID()

    var body: some View {
        Group {
            if model.showsPages(in: window) {
                pages()
            } else if model.presentsPages {
                OnboardingElsewhere { model.movePages(to: window) }
            } else {
                shell()
            }
        }
        .onAppear { model.attach(window: window) }
        .onDisappear { model.detach(window: window) }
        .onChange(of: model.pageWindow) { _, owner in
            if owner == nil { model.attach(window: window) }
        }
        // While the pages show there is no shell to notice: an account added in Settings, or
        // the accounts coming back after a Node rebind, reach the gate from the store.
        .onReceive(MailStoreChangeSignal.mainThreadChanges) { scope in
            if scope == .accounts || scope == .all { model.accountsMayHaveChanged() }
        }
    }
}
#endif

/// The session's Auto Draft card and row markers, kept current without the whole root observing them.
private struct AutoDraftWiring: ViewModifier {
    let card: AutoDraftCardModel?
    let markers: AutoDraftMarkers?
    let lastMessageID: String?
    @Binding var shownMessageID: String?

    func body(content: Content) -> some View {
        if let card, let markers {
            content
                .modifier(AutoDraftKeysModifier(markers: markers))
                .onChange(of: lastMessageID, initial: true) { _, id in card.show(messageID: id) }
                .onReceive(card.$draft) { shownMessageID = $0?.messageID.rawValue }
        } else {
            content
        }
    }
}
