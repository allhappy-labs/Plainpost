import Combine
import Foundation
import PlainpostCore

/// The mailbox's destination, split tab, selection and list/reader route,
/// independent of any platform UI. PlainpostRootView owns one; a future
/// iPhone UI shares it.
@MainActor
final class MailboxController: ObservableObject {
    enum Direction { case previous, next }

    @Published var selectedDestination: PlainpostDestination {
        // Only All Inboxes can be narrowed to a folder or Starred; every other destination closes it.
        didSet {
            if selectedDestination != .allInboxes, selectedRowsSource != nil { selectedRowsSource = nil }
            if selectedDestination != oldValue { clearSelection() }
            if selectedDestination != .allInboxes { readerOrigin = nil }
            updateInboxSplit()
        }
    }
    /// What the Mac mail list is narrowed to under All Inboxes: an account folder, or Starred;
    /// nil for the destination itself. Choosing any destination clears it.
    @Published private(set) var selectedRowsSource: FolderRowsModel.Source? {
        didSet {
            if selectedRowsSource != oldValue { clearSelection() }
            updateInboxSplit()
        }
    }
    /// The Inbox split tab the list shows (the header's tabs, Tab/⇧Tab, the iPhone chips).
    /// Another tab is another list, so the selection clears.
    @Published var selectedSplitID: InboxSplitID = .important {
        willSet {
            #if os(macOS)
            if newValue != selectedSplitID { MailPerfProbe.splitWillChange(to: newValue.rawValue) }
            #endif
        }
        didSet {
            if selectedSplitID != oldValue { clearSelection() }
            updateInboxSplit()
        }
    }
    /// Whether this session's mail can be split (a store-backed runtime); previews and a Sync
    /// Node authority's runtime show the Inbox whole.
    var supportsSplits = false {
        didSet { updateInboxSplit() }
    }
    /// The split the Smart Inbox list reads: `selectedSplitID` while the list shows split tabs
    /// on Smart Inbox, else nil (the whole Inbox). The session reloads the Inbox when it changes.
    @Published private(set) var inboxSplit: InboxSplitID?
    /// The split the Mac list reads an account's Inbox folder with, under an account scope.
    var accountInboxSplit: InboxSplitID? {
        guard showsSplitTabs, case .folder(let folder)? = selectedRowsSource, folder.role == .inbox else { return nil }
        return selectedSplitID
    }
    /// Whether the list shows split tabs: Smart Inbox, or on the Mac an account's Inbox under
    /// an account scope. Splits are Smart Inbox's, so only while it is on.
    var showsSplitTabs: Bool {
        guard supportsSplits, smartInboxEnabled else { return false }
        switch selectedRowsSource {
        case nil: return selectedDestination == .smartInbox
        #if os(macOS)
        case .folder(let folder)?: return folder.role == .inbox
        #endif
        default: return false
        }
    }

    private func updateInboxSplit() {
        let split = showsSplitTabs && selectedRowsSource == nil ? selectedSplitID : nil
        if inboxSplit != split { inboxSplit = split }
    }
    /// The Mac list's bulk selection (X, ⇧J/⇧K, ⇧-click, ⌘-click, ⌘A), apart from the focused
    /// row the reader follows. Another mailbox, folder, split tab or scope clears it, and so
    /// does opening a conversation; rows leaving the list drop out of it (`reportListRows`).
    @Published var selection = MailSelection() {
        didSet { if selection.isEmpty { awaitingRows = [] } }
    }
    /// Selected rows an Undo just brought back, kept through list reports until the first
    /// one after the Undo's reprojection (`listReprojected`): a report from before it doesn't
    /// have them yet, and one after it that still doesn't list them drops them.
    private var awaitingRows: Set<String> = []
    /// Counts `listReprojected` calls; `awaitingSince` is the count when the rows were restored.
    private var reprojections: UInt64 = 0
    private var awaitingSince: UInt64 = 0
    var selectedMessageIDs: Set<String> { selection.ids }
    var selectionAnchor: String? { selection.anchor }
    /// The account folder the Mac mail list is narrowed to; nil for Starred or none.
    var selectedFolder: MailFolderRef? {
        if case let .folder(folder) = selectedRowsSource { return folder }
        return nil
    }
    /// The Mac mail list shows Starred: starred conversations across accounts, or of one.
    var showsStarred: Bool {
        if case .starred = selectedRowsSource { return true }
        return false
    }
    @Published var selectedMessageID: String? {
        didSet { if selectedMessageID != autoFocusedMessageID { autoFocusedMessageID = nil } }
    }
    /// The selected message while the reader shows it; nil while the list shows, where the
    /// selection is only the keys' cursor. Opening, not focusing, marks a conversation read.
    var openedMessageID: String? {
        guard case .reader = mailboxNavigation.route else { return nil }
        return selectedMessageID
    }
    /// The row `ensureListFocus` focused on its own, until the focus moves. It isn't a move by
    /// the user, so it doesn't stop an Undo from putting the focus back (`currentNavigationIntent`).
    private var autoFocusedMessageID: String?
    @Published var mailboxNavigation: MailboxWorkspaceNavigationState
    @Published var currentMailboxScrollItems: [MailboxScrollItem]
    @Published private(set) var navigationRevision: UInt64
    /// iPhone unread filter; macOS leaves this false.
    @Published var unreadOnly: Bool
    /// Messages opened while the unread filter was on. They stay listed, though now read,
    /// while the reader is open, so ⌃⌄ keeps stepping through them; Back drops them, so the
    /// list shows only unread mail again.
    @Published private(set) var keptUnreadIDs: Set<String> = []
    /// Whether showing a list restores the message last selected in it. A split view shows
    /// that selection in its reader, so macOS and iPad keep it. The iPhone list has no visible
    /// selection, so it turns this off: a restored ID would count as a human open and mark a
    /// message read that the user can't see (for example, one just marked unread).
    var restoresListSelection = true
    private(set) var smartInboxEnabled = true

    func applySmartInboxEnabled(_ enabled: Bool) {
        smartInboxEnabled = enabled
        updateInboxSplit()
        if !enabled && selectedDestination == .smartInbox {
            enterMailbox(.allInboxes)
        }
    }

    private func availableDestination(_ destination: PlainpostDestination) -> PlainpostDestination {
        destination == .smartInbox && !smartInboxEnabled ? .allInboxes : destination
    }
    let scrollRuntime: MailboxScrollRuntime
    /// Called after every open/return so a platform can react (the old iOS column hack attaches here).
    var onRouteChange: (MailboxWorkspaceRoute) -> Void
    /// A message opened in the reader.
    var didOpenMessage: (String) -> Void = { _ in }

    init(
        destination: PlainpostDestination,
        selectedMessageID: String?,
        navigation: MailboxWorkspaceNavigationState
    ) {
        self.selectedDestination = destination
        self.selectedMessageID = selectedMessageID
        self.mailboxNavigation = navigation
        self.currentMailboxScrollItems = []
        self.navigationRevision = 0
        self.unreadOnly = false
        self.scrollRuntime = MailboxScrollRuntime()
        self.onRouteChange = { _ in }
        updateInboxSplit()
    }

    /// Empties the bulk selection, without publishing when it already is.
    func clearSelection() {
        if !selection.isEmpty || selection.anchor != nil { selection.clear() }
    }

    /// Puts back a selection an Undo restores; its rows stay selected until the list lists
    /// them again (`reportListRows`).
    func restoreSelection(_ restored: MailSelection) {
        selection = restored
        awaitingRows = restored.ids
        awaitingSince = reprojections
    }

    /// The list was reprojected after an Undo restored its rows: the next settled report
    /// settles the restored selection too.
    func listReprojected() {
        reprojections &+= 1
    }

    /// The list reported its rows (a reload, a sync, another device): the selection keeps only
    /// listed rows. A report made while the list is still loading says nothing about what
    /// left, so it changes nothing; nor does one with no rows, unless the list has settled
    /// empty (`settledEmpty`: loaded, no rows, no more pages). Rows an Undo just restored wait
    /// for the first report after its reprojection. On the Mac a settled list keeps a focused row.
    func reportListRows(_ items: [MailboxScrollItem], isLoading: Bool, settledEmpty: Bool = false) {
        // The same rows publish nothing: each publish updates the whole Mac window (#47).
        if currentMailboxScrollItems != items { currentMailboxScrollItems = items }
        guard !isLoading else { return }
        let listed = items.compactMap { MailboxScrollRuntime.messageID(from: $0.id) }
        #if os(macOS)
        if !listed.isEmpty { ensureListFocus(orderedIDs: listed) }
        #endif
        guard !selection.isEmpty, !listed.isEmpty || settledEmpty else { return }
        awaitingRows.subtract(listed)
        if reprojections != awaitingSince { awaitingRows = [] }
        selection.reconcile(with: listed + awaitingRows.filter(selection.ids.contains))
    }

    /// A row leaves the list (an archive, a move): the list's rows without it at once, and the focused row the Mac
    /// keeps (`ensureListFocus`) in the same update, rather than in the ones after the list reports its rows again:
    /// each update of the Mac window is a full pass of it (#47).
    func listRowsRemoving(_ messageID: String) {
        let surviving = currentMailboxScrollItems.filter { $0.id != MailboxScrollID.message(messageID) }
        if surviving.count != currentMailboxScrollItems.count { currentMailboxScrollItems = surviving }
        #if os(macOS)
        let listed = surviving.compactMap { MailboxScrollRuntime.messageID(from: $0.id) }
        if !listed.isEmpty { ensureListFocus(orderedIDs: listed) }
        #endif
    }

    /// Keeps a focused row on the list for the keys: with nothing focused, or a row no longer
    /// listed, the first row. Only on the list, and it never opens the reader.
    func ensureListFocus(orderedIDs: [String]) {
        guard case .list = mailboxNavigation.route, restoresListSelection, let first = orderedIDs.first else { return }
        if let focused = selectedMessageID, orderedIDs.contains(focused) { return }
        selectedMessageID = first
        autoFocusedMessageID = first
    }

    /// A ⌘-click (in or out of the selection) or ⇧-click (`extending`: the range from the
    /// anchor) on a row of `orderedIDs`. Starting a selection, the focused row is its first
    /// row and anchor, as ⇧J/⇧K start from it.
    func clickSelect(_ messageID: String, extending: Bool, orderedIDs: [String]) {
        seedSelectionFromFocus(orderedIDs: orderedIDs, unless: extending ? nil : messageID)
        if extending {
            selection.extend(to: messageID, orderedIDs: orderedIDs)
        } else {
            selection.toggle(messageID)
        }
    }

    /// With nothing selected, selects the focused row (when it is listed and isn't `excluded`)
    /// and anchors there.
    func seedSelectionFromFocus(orderedIDs: [String], unless excluded: String? = nil) {
        guard selection.isEmpty, let focused = selectedMessageID, focused != excluded,
              orderedIDs.contains(focused) else { return }
        selection.toggle(focused)
    }

    func setUnreadOnly(_ isOn: Bool) {
        unreadOnly = isOn
        keptUnreadIDs = []
    }

    /// Clears the unread filter and the rows it kept (leaving a mailbox).
    func resetFilters() {
        setUnreadOnly(false)
    }

    /// Points the list back at `destination` after Search closes, only if opening a hit moved
    /// it. The split tab and Unread Only stay: the user is back on the same list.
    func returnFromSearch(to destination: PlainpostDestination) {
        guard selectedDestination != destination else { return }
        setDestination(destination)
        showList(currentListContext())
    }

    /// Shows `destination`'s list with its filters cleared, turning Unread Only on when asked
    /// (the iPhone entering a mailbox from Mailboxes).
    func enterMailbox(_ destination: PlainpostDestination) {
        setDestination(destination)
        resetFilters()
        showList(currentListContext())
    }

    /// `rows` narrowed by the unread filter. A split tab narrows the rows where they are read.
    func visibleRows(_ rows: [MessageRowModel]) -> [MessageRowModel] {
        rows.filter { row in !unreadOnly || row.isUnread || keptUnreadIDs.contains(row.id) }
    }

    func listContext(destination: PlainpostDestination) -> MailboxListContext {
        .mailbox(destination: destination)
    }

    func currentListContext() -> MailboxListContext {
        listContext(destination: selectedDestination)
    }

    /// Shows one account folder: All Inboxes narrowed to it.
    func openFolder(_ folder: MailFolderRef) {
        setDestination(.allInboxes)
        selectedRowsSource = .folder(folder)
    }

    /// Shows Starred: All Inboxes narrowed to the starred conversations of every account, or
    /// of `accountID`'s.
    func openStarred(accountID: AccountID? = nil) {
        setDestination(.allInboxes)
        selectedRowsSource = .starred(accountID)
    }

    /// Shows Done: All Inboxes narrowed to the Done conversations of every account, or of
    /// `accountID`'s.
    func openDone(accountID: AccountID? = nil) {
        setDestination(.allInboxes)
        selectedRowsSource = .done(accountID)
    }

    /// Shows Muted: All Inboxes narrowed to the muted conversations of every account, or of
    /// `accountID`'s.
    func openMuted(accountID: AccountID? = nil) {
        setDestination(.allInboxes)
        selectedRowsSource = .muted(accountID)
    }

    /// Shows one label's conversations: All Inboxes narrowed to them, across accounts or of
    /// `accountID`'s.
    func openLabel(_ id: String, accountID: AccountID? = nil) {
        setDestination(.allInboxes)
        selectedRowsSource = .label(id, accountID)
    }

    /// The label the mail list shows; nil for any other list.
    var shownLabelID: String? {
        if case let .label(id, _) = selectedRowsSource { return id }
        return nil
    }

    /// The Mac mail list shows Muted: the muted conversations, and above them the muted senders.
    var showsMuted: Bool {
        if case .muted = selectedRowsSource { return true }
        return false
    }

    /// The Mac mail list shows Done: the Done conversations across accounts, or of one.
    var showsDone: Bool {
        if case .done = selectedRowsSource { return true }
        return false
    }

    /// Puts back the folder or Starred All Inboxes was narrowed to, keeping the route: the
    /// rail's Mail returning from Calendar to a thread read there.
    func restoreRowsSource(_ source: FolderRowsModel.Source) {
        if selectedDestination != .allInboxes { selectedDestination = .allInboxes }
        selectedRowsSource = source
    }

    /// Returns to All Inboxes when the open folder's account is no longer listed: gone from the
    /// directory, or the only account left where a sidebar lists no folders for a single
    /// account (the iPad's). The Mac drawer lists even one account's folders, under its scope,
    /// so it passes `listsSingleAccount`. An empty directory hasn't loaded and changes nothing.
    func reconcileFolder(withDirectory sections: [MailboxAccountSection], listsSingleAccount: Bool = false) {
        guard !sections.isEmpty else { return }
        reconcileFolder(withAccounts: sections.count > 1 || listsSingleAccount ? Set(sections.map(\.id)) : [])
    }

    /// Returns to All Inboxes when the open folder's account, or one account's Starred's or
    /// Done's, is gone.
    func reconcileFolder(withAccounts accounts: Set<AccountID>) {
        let accountID: AccountID? = switch selectedRowsSource {
        case .folder(let folder)?: folder.accountID
        case .starred(let accountID?)?, .done(let accountID?)?, .muted(let accountID?)?, .label(_, let accountID?)?: accountID
        case .starred(nil)?, .done(nil)?, .muted(nil)?, .label(_, nil)?, nil: nil
        }
        guard let accountID, !accounts.contains(accountID) else { return }
        setDestination(.allInboxes)
    }

    func setDestination(_ destination: PlainpostDestination) {
        selectedRowsSource = nil
        let destination = availableDestination(destination)
        guard let outgoingContext = outgoingListContext() else {
            selectedDestination = destination
            return
        }
        MailboxNavigationBoundarySetter.setDestination(
            from: selectedDestination,
            to: destination,
            runtime: scrollRuntime,
            selectedMessageID: selectedMessageID,
            capture: { location in
                self.saveScrollLocation(location, for: outgoingContext)
            },
            assign: { self.selectedDestination = $0 }
        )
    }

    func outgoingListContext() -> MailboxListContext? {
        guard selectedDestination.workAreaKind == .mailbox,
              case let .list(context) = mailboxNavigation.route
        else {
            return nil
        }
        return context
    }

    func readerRouteMatches(_ context: MailboxListContext) -> Bool {
        guard case let .reader(messageID, returnContext) = mailboxNavigation.route else {
            return false
        }
        return returnContext == context && selectedMessageID == messageID
    }

    func recordNavigationIntent() {
        navigationRevision &+= 1
    }

    func currentNavigationIntent() -> MailboxNavigationIntent {
        MailboxNavigationIntent(
            destination: selectedDestination,
            route: mailboxNavigation.route,
            // A row the list focused on its own isn't where the user went.
            selectedMessageID: selectedMessageID == autoFocusedMessageID ? nil : selectedMessageID,
            revision: navigationRevision
        )
    }

    /// Opens `messageID` in the reader. A message opened from anywhere but the open folder's
    /// own list (search, a notification, Ask Mail) closes the folder, so the list and the
    /// reader agree; the folder list passes `keepingFolder`.
    func openMessage(
        _ messageID: String,
        destination: PlainpostDestination,
        from context: MailboxListContext,
        keepingFolder: Bool = false
    ) {
        // §7.1 item 8: the open until the conversation's messages are in the reader.
        InteractionSignposts.begin(.conversationOpen) { model in
            model.selectedThread.messages.contains { $0.id == messageID }
        }
        if !keepingFolder { selectedRowsSource = nil }
        readerOrigin = nil
        recordNavigationIntent()
        let isSmartInboxContext = context == .mailbox(destination: .smartInbox)
        // An open conversation is what the keys act on; a selection would only be hidden.
        clearSelection()
        let availableDestination = availableDestination(destination)
        let availableContext: MailboxListContext = !smartInboxEnabled && (destination == .smartInbox || isSmartInboxContext)
            ? .mailbox(destination: availableDestination) : context
        selectedDestination = availableDestination
        selectedMessageID = messageID
        if unreadOnly { keptUnreadIDs.insert(messageID) }
        didOpenMessage(messageID)
        mailboxNavigation.openReader(messageID: messageID, from: availableContext)
        onRouteChange(mailboxNavigation.route)
    }

    func openMessage(
        _ messageID: String,
        from context: MailboxListContext
    ) {
        openMessage(
            messageID,
            destination: selectedDestination,
            from: context
        )
    }

    /// The view a conversation was opened from when it isn't a mail list (Reminders): the drawer
    /// keeps showing it, and Back goes there.
    @Published var readerOrigin: PlainpostDestination?

    func returnToList() {
        recordNavigationIntent()
        mailboxNavigation.returnFromReader()
        keptUnreadIDs = []
        if !restoresListSelection { selectedMessageID = nil }
        onRouteChange(mailboxNavigation.route)
        if let origin = readerOrigin {
            readerOrigin = nil
            selectedDestination = origin
        }
    }

    func showList(_ context: MailboxListContext) {
        if case let .list(current) = mailboxNavigation.route, current != context { clearSelection() }
        if !restoresListSelection {
            selectedMessageID = nil
        } else if mailboxNavigation.route != .list(context) {
            selectedMessageID = mailboxNavigation.location(for: context)
                .selectedMessageID
        }
        mailboxNavigation.showList(context)
    }

    func saveScrollLocation(
        _ location: MailboxScrollLocation,
        for context: MailboxListContext
    ) {
        guard mailboxNavigation.route == .list(context) else { return }
        mailboxNavigation.save(location, for: context)
    }

    func resolveRestoration(
        for context: MailboxListContext,
        availableItems: [MailboxScrollItem],
        availableMessageIDs: [String],
        isRefresh: Bool
    ) -> MailboxScrollRestoration? {
        if isRefresh {
            mailboxNavigation.prepareRefreshRestoration(
                for: context,
                availableItems: availableItems,
                availableMessageIDs: availableMessageIDs
            )
        } else {
            mailboxNavigation.prepareListRestoration(
                for: context,
                availableItems: availableItems,
                availableMessageIDs: availableMessageIDs
            )
        }
        return mailboxNavigation.consumeRestoration(for: context)
    }

    func adjacentMessageID(_ direction: Direction, in orderedMessageIDs: [String]) -> String? {
        guard let current = selectedMessageID,
              let index = orderedMessageIDs.firstIndex(of: current) else { return nil }
        let target = direction == .next ? index + 1 : index - 1
        return orderedMessageIDs.indices.contains(target) ? orderedMessageIDs[target] : nil
    }
}
