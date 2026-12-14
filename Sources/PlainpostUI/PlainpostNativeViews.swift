import SwiftUI
import PlainpostCore
#if os(macOS)
import AppKit
#endif

public struct PlainpostSidebar: View {
    @Binding var selection: PlainpostDestination
    let viewModel: InboxViewModel
    let smartInboxActivity: SmartInboxActivityPresentation?
    let smartInboxActivityActionInFlight: Bool
    let smartInboxActivityActionMessage: String?
    let pauseSmartInbox: (String) -> Void
    let resumeSmartInbox: (String) -> Void
    /// The Calendar destination appears only for a Node whose calendar
    /// capability is enabled.
    var showsCalendar = false
    var smartInboxEnabled = true
    /// Each account's folders, listed after the shared sections when there is more than one
    /// account; choosing a folder shows only that account's mail there.
    var accountSections: [MailboxAccountSection] = []
    /// The account folder the mail list is narrowed to, if any.
    var selectedFolder: MailFolderRef?
    var openFolder: (MailFolderRef) -> Void = { _ in }
    /// Starred (starred conversations across accounts) is the mail list's selection.
    var showsStarred = false
    var openStarred: () -> Void = {}
    /// How many conversations Starred lists.
    var starredCount: StarredCountModel?
    /// Scheduled and Follow-ups, when a Sync Node account offers them, with their counts.
    var scheduledMailDestinations: [PlainpostDestination] = []
    var scheduledMailCounts: [PlainpostDestination: Int] = [:]
    @AppStorage(CollapsedMailboxAccounts.storageKey) private var collapsedAccounts = CollapsedMailboxAccounts()

    private let favoriteDestinations: [PlainpostDestination] = [
        .smartInbox
    ]
    private let libraryDestinations: [PlainpostDestination] = [
        .drafts, .sent, .archive, .trash
    ]
    private let agentDestinations: [PlainpostDestination] = [
        .approvalQueue, .aiIndexStatus
    ]

    public init(selection: Binding<PlainpostDestination>, viewModel: InboxViewModel) {
        self.init(
            selection: selection,
            viewModel: viewModel,
            smartInboxActivity: nil,
            smartInboxActivityActionInFlight: false,
            smartInboxActivityActionMessage: nil,
            pauseSmartInbox: { _ in },
            resumeSmartInbox: { _ in }
        )
    }

    @_spi(DesignPreview)
    public init(
        selection: Binding<PlainpostDestination>,
        viewModel: InboxViewModel,
        designSmartInboxActivity: SmartInboxActivityPresentation?
    ) {
        self.init(
            selection: selection,
            viewModel: viewModel,
            smartInboxActivity: designSmartInboxActivity,
            smartInboxActivityActionInFlight: false,
            smartInboxActivityActionMessage: nil,
            pauseSmartInbox: { _ in },
            resumeSmartInbox: { _ in }
        )
    }

    /// Design preview: the sidebar with each account's standard folders and the given unread
    /// counts (by account, then folder path).
    @_spi(DesignPreview)
    public init(
        selection: Binding<PlainpostDestination>,
        viewModel: InboxViewModel,
        designAccounts: [Account],
        designUnread: [AccountID: [String: Int]] = [:]
    ) {
        let mailboxes: [Mailbox] = designAccounts.flatMap { account -> [Mailbox] in
            [("INBOX", "\\Inbox"), ("Drafts", "\\Drafts"), ("Sent", "\\Sent"), ("Archive", "\\Archive"), ("Trash", "\\Trash")]
                .map { path, specialUse in
                    Mailbox(id: MailboxID("\(account.id.rawValue)-\(path)"), accountID: account.id,
                            name: path, path: path, specialUse: specialUse)
                }
        }
        self.init(
            selection: selection,
            viewModel: viewModel,
            smartInboxActivity: nil,
            smartInboxActivityActionInFlight: false,
            smartInboxActivityActionMessage: nil,
            pauseSmartInbox: { _ in },
            resumeSmartInbox: { _ in },
            accountSections: MailboxDirectoryModel.sections(
                accounts: designAccounts, mailboxes: mailboxes, unreadCounts: designUnread
            )
        )
    }

    init(
        selection: Binding<PlainpostDestination>,
        viewModel: InboxViewModel,
        smartInboxActivity: SmartInboxActivityPresentation?,
        smartInboxActivityActionInFlight: Bool,
        smartInboxActivityActionMessage: String?,
        pauseSmartInbox: @escaping (String) -> Void,
        resumeSmartInbox: @escaping (String) -> Void,
        showsCalendar: Bool = false,
        smartInboxEnabled: Bool = true,
        accountSections: [MailboxAccountSection] = [],
        selectedFolder: MailFolderRef? = nil,
        openFolder: @escaping (MailFolderRef) -> Void = { _ in },
        showsStarred: Bool = false,
        openStarred: @escaping () -> Void = {},
        starredCount: StarredCountModel? = nil,
        scheduledMailDestinations: [PlainpostDestination] = [],
        scheduledMailCounts: [PlainpostDestination: Int] = [:]
    ) {
        self.showsStarred = showsStarred
        self.openStarred = openStarred
        self.starredCount = starredCount
        self.scheduledMailDestinations = scheduledMailDestinations
        self.scheduledMailCounts = scheduledMailCounts
        self.accountSections = accountSections
        self.selectedFolder = selectedFolder
        self.openFolder = openFolder
        self.showsCalendar = showsCalendar
        self.smartInboxEnabled = smartInboxEnabled
        self._selection = selection
        self.viewModel = viewModel
        self.smartInboxActivity = smartInboxActivity
        self.smartInboxActivityActionInFlight = smartInboxActivityActionInFlight
        self.smartInboxActivityActionMessage = smartInboxActivityActionMessage
        self.pauseSmartInbox = pauseSmartInbox
        self.resumeSmartInbox = resumeSmartInbox
    }

    public var body: some View {
        VStack(spacing: 0) {
            List(selection: Binding<PlainpostSidebarItem?>(
                get: { PlainpostSidebarItem.current(destination: selection, folder: selectedFolder, starred: showsStarred) },
                set: { item in
                    item?.apply(selectDestination: { selection = $0 }, openFolder: openFolder, openStarred: openStarred)
                }
            )) {
                Section("Favorites") {
                    if smartInboxEnabled {
                        ForEach(favoriteDestinations) { destination in
                            sidebarRow(destination)
                        }
                    }
                    sidebarRow(.allInboxes)
                    // Starred conversations of every account, wherever they're filed.
                    StarredSidebarRow(model: starredCount)
                        .tag(PlainpostSidebarItem.starred)
                    #if os(macOS)
                    if showsCalendar {
                        sidebarRow(.calendar)
                    }
                    #endif
                }

                Section("Smart Mailboxes") {
                    ForEach(scheduledMailDestinations) { destination in
                        Label(destination.title, systemImage: destination.systemImage)
                            .symbolRenderingMode(.hierarchical)
                            .badge(scheduledMailCounts[destination] ?? 0)
                            .accessibilityElement(children: .combine)
                            .accessibilityIdentifier("sidebar.\(destination.rawValue)")
                            .tag(PlainpostSidebarItem.destination(destination))
                    }
                }

                Section("Library") {
                    ForEach(libraryDestinations) { destination in
                        sidebarRow(destination)
                    }
                }

                Section("Agent") {
                    ForEach(agentDestinations) { destination in
                        sidebarRow(destination)
                    }
                }

                ForEach(Self.listedAccountSections(accountSections)) { section in
                    // The sidebar's disclosure control, as in Mail; remembered like the iPhone's.
                    Section(isExpanded: Binding(
                        get: { !collapsedAccounts.contains(section.id) },
                        set: { collapsedAccounts.setCollapsed(!$0, for: section.id) }
                    )) {
                        ForEach(section.folders) { folder in
                            folderRow(folder)
                        }
                    } header: {
                        VStack(alignment: .leading, spacing: 1) {
                            Text(section.title)
                            if let status = section.status.message {
                                Label(status, systemImage: "exclamationmark.triangle.fill")
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                                    .accessibilityIdentifier("mailboxes.account-status.\(section.id.rawValue)")
                            }
                        }
                        .accessibilityElement(children: .combine)
                        .accessibilityIdentifier("mailboxes.account.\(section.id.rawValue)")
                    }
                }
            }
            .listStyle(.sidebar)
            .scrollContentBackground(.hidden)
#if os(macOS)
            // Keep the native sidebar material uniform beneath the titlebar.
            // macOS otherwise adds a top scroll-edge treatment to this List.
            .scrollEdgeEffectHidden(true, for: .top)
#endif

            if smartInboxEnabled, let smartInboxActivity {
                SmartInboxActivitySection(
                    presentation: smartInboxActivity,
                    isActionInFlight: smartInboxActivityActionInFlight,
                    actionMessage: smartInboxActivityActionMessage,
                    pause: pauseSmartInbox,
                    resume: resumeSmartInbox
                )
                Divider()
            }

            HStack(spacing: PlainpostTokens.Spacing.s) {
                Image(systemName: "lock.shield.fill")
                    .font(.title3)
                    .foregroundStyle(.tint)
                VStack(alignment: .leading, spacing: 1) {
                    Text("Mail stays on this device")
                        .font(.caption.weight(.medium))
                    Text(footerDetail)
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
                Spacer(minLength: 0)
#if os(macOS)
                SettingsLink {
                    Image(systemName: "gearshape")
                }
                .labelStyle(.iconOnly)
                .mailGlassButtonStyle()
                .help("Settings (⌘,)")
                .accessibilityLabel("Settings")
#endif
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 10)
            .background(.bar)
            .overlay(alignment: .top) {
                Divider()
            }
        }
        .navigationTitle("Plainpost")
        .navigationSplitViewColumnWidth(min: 190, ideal: 210, max: 300)
    }

    @ViewBuilder
    private func sidebarRow(_ destination: PlainpostDestination) -> some View {
        Label(destination.title, systemImage: destination.systemImage)
            .symbolRenderingMode(.hierarchical)
            .badge(badge(for: destination) ?? 0)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("mailbox.sidebar.\(destination.rawValue)")
            // List selection traits must be attached to the final row view.
            // Wrapping a tagged Label in a conditional badge branch causes
            // SwiftUI to lose the tag, leaving every sidebar row inert.
            .tag(PlainpostSidebarItem.destination(destination))
    }

    /// The account sections the sidebar lists: one per account, but none for a single account,
    /// whose mail All Inboxes already is.
    static func listedAccountSections(_ sections: [MailboxAccountSection]) -> [MailboxAccountSection] {
        sections.count > 1 ? sections : []
    }

    /// Under "Mail stays on this device": how many accounts, or the one account's address.
    private var footerDetail: String {
        if accountSections.count > 1 { return "\(accountSections.count) accounts" }
        return viewModel.accountIdentity?.email ?? "Private by default"
    }

    private func folderRow(_ folder: MailboxFolder) -> some View {
        let ref = MailFolderRef(accountID: folder.accountID, path: folder.path, name: folder.name, role: folder.role)
        return Label(folder.name, systemImage: MailboxFolder.systemImage(for: folder.role))
            .symbolRenderingMode(.hierarchical)
            .badge(folder.unread)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("mailbox.sidebar.folder.\(folder.id)")
            // The tag stays the row's last modifier, as for the destination rows.
            .tag(PlainpostSidebarItem.folder(ref))
    }

    private func badge(for destination: PlainpostDestination) -> Int? {
        viewModel.sidebarItems.first { $0.title == destination.title }?.badge
    }

}

struct InboxPaginationFooterPresentation: Equatable {
    let isVisible: Bool
    let label: String

    static func make(
        hasMoreRows: Bool,
        isLoadingMore: Bool,
        isMailboxSyncDisabled: Bool = false
    ) -> Self {
        Self(isVisible: hasMoreRows && !isMailboxSyncDisabled, label: "Loading more messages")
    }
}

struct DisabledMailboxSyncPresentation: Equatable {
    let title: String
    let detail: String
    let actionTitle: String
    let isEnabling: Bool

    static func make(
        destination: PlainpostDestination,
        isDisabled: Bool,
        isEnabling: Bool
    ) -> Self? {
        guard isDisabled, destination == .sent || destination == .archive else {
            return nil
        }
        return Self(
            title: "\(destination.title) sync is turned off",
            detail: "Enable sync to download messages from \(destination.title).",
            actionTitle: "Enable \(destination.title) sync",
            isEnabling: isEnabling
        )
    }
}

enum MailboxSettledAnchorMeasurementCapture: Equatable {
    case accepted(MailboxScrollLocation?)
    case rejected(MailboxSettledAnchorMeasurementRequest?)
}

@MainActor
func captureSettledMailboxScrollLocation(
    runtime: MailboxScrollRuntime,
    request: MailboxSettledAnchorMeasurementRequest,
    contextToken: MailboxScrollContextToken,
    anchorViewportOffset: Double,
    selectedMessageID: String?
) -> MailboxSettledAnchorMeasurementCapture {
    guard runtime.acceptSettledAnchorMeasurement(
        request,
        using: contextToken,
        anchorViewportOffset: anchorViewportOffset
    ) else {
        return .rejected(
            runtime.authoritativeSettledAnchorMeasurementRequest()
        )
    }
    return .accepted(
        runtime.capture(
            reason: .scrollSettled,
            selectedMessageID: selectedMessageID
        )
    )
}

@MainActor
enum MailboxScrollCorrectionBoundary: Equatable {
    case continuousGeometry
    case scrollSettled
}

struct MailboxScrollSurfaceRestorationInput: Equatable {
    let context: MailboxListContext
    let orderedItems: [MailboxScrollItem]
    let orderedMessageIDs: [String]
}

struct MailboxScrollGeometrySnapshot: Equatable {
    let contentOffsetY: CGFloat
    let contentHeight: CGFloat
    let containerHeight: CGFloat
    let topContentInset: CGFloat

    var isReadyForRestoration: Bool {
        contentHeight > 0 && containerHeight > 0
    }
}

#if os(macOS)
@MainActor
final class MailboxNativeScrollViewRuntime {
    private weak var scrollView: NSScrollView?
    private var installedToken: MailboxScrollContextToken?
    private var pendingRestoration: (
        token: MailboxScrollContextToken,
        contentOffsetY: CGFloat
    )?

    var hasPendingRestoration: Bool {
        pendingRestoration != nil
    }

    func install(
        _ scrollView: NSScrollView,
        using token: MailboxScrollContextToken
    ) {
        self.scrollView = scrollView
        installedToken = token
        applyPendingRestoration()
    }

    /// Asks the table for the height of the rows on screen, and a screenful below, again. Rows
    /// above are left to scrolling: growing them here would push the top row down the list.
    func remeasureVisibleRows() {
        guard let scrollView, let table = scrollView.documentView as? NSTableView, table.numberOfRows > 0 else { return }
        let visible = table.rows(in: scrollView.contentView.bounds)
        let lower = max(0, visible.location)
        let upper = min(table.numberOfRows, visible.location + visible.length * 2)
        guard lower < upper else { return }
        table.noteHeightOfRows(withIndexesChanged: IndexSet(integersIn: lower..<upper))
    }

    func restore(
        to contentOffsetY: CGFloat,
        using token: MailboxScrollContextToken
    ) {
        pendingRestoration = (token, max(0, contentOffsetY))
        applyPendingRestoration()
    }

    private func applyPendingRestoration() {
        guard let scrollView,
              let documentView = scrollView.documentView,
              let pendingRestoration,
              installedToken == pendingRestoration.token,
              scrollView.contentView.bounds.height > 0,
              documentView.bounds.height > 0
        else {
            return
        }
        let maximumY = max(
            0,
            documentView.bounds.height - scrollView.contentView.bounds.height
        )
        var origin = scrollView.contentView.bounds.origin
        origin.y = min(pendingRestoration.contentOffsetY, maximumY)
        scrollView.contentView.scroll(to: origin)
        scrollView.reflectScrolledClipView(scrollView.contentView)
        self.pendingRestoration = nil
    }
}

/// Makes the list's table the first time it's asked for.
@MainActor
final class MacMailListTableBox {
    private var made: MacMailListTableController?
    var controller: MacMailListTableController {
        if let made { return made }
        let controller = MacMailListTableController()
        made = controller
        return controller
    }
}

private struct MailboxNativeScrollViewReader: NSViewRepresentable {
    let install: @MainActor (NSScrollView) -> Void

    func makeNSView(context: Context) -> NSView {
        let view = NSView(frame: .zero)
        resolveScrollView(from: view)
        return view
    }

    func updateNSView(_ nsView: NSView, context: Context) {
        resolveScrollView(from: nsView)
    }

    private func resolveScrollView(from view: NSView) {
        DispatchQueue.main.async {
            if let scrollView = Self.listScrollView(for: view) { install(scrollView) }
        }
    }

    /// The list's scroll view: the nearest one around this reader, which sits on the list. A
    /// neighbour's scroll view (the pinned folder drawer beside the list) never counts, so the
    /// list's position isn't restored onto the drawer.
    static func listScrollView(for view: NSView) -> NSScrollView? {
        let anchor = view.convert(NSPoint(x: view.bounds.midX, y: view.bounds.midY), to: nil)
        var ancestor: NSView? = view
        while let current = ancestor {
            let candidates = descendantScrollViews(in: current)
            if let containing = candidates.first(where: { $0.convert($0.bounds, to: nil).contains(anchor) }) {
                return containing
            }
            ancestor = current.superview
        }
        return nil
    }

    private static func descendantScrollViews(in view: NSView) -> [NSScrollView] {
        if let scrollView = view as? NSScrollView { return [scrollView] }
        return view.subviews.flatMap(descendantScrollViews(in:))
    }
}
#endif

@MainActor
final class MailboxScrollRestorationRuntime {
    private var pendingViewportOffsetAdjustment: Double?
    private var pendingInitialRestoration: (
        token: MailboxScrollContextToken,
        input: MailboxScrollSurfaceRestorationInput
    )?

    var hasPendingViewportOffsetAdjustment: Bool {
        pendingViewportOffsetAdjustment != nil
    }

    func scheduleViewportOffsetAdjustment(_ value: Double) {
        pendingViewportOffsetAdjustment = value
    }

    func clearViewportOffsetAdjustment() {
        pendingViewportOffsetAdjustment = nil
    }

    func deferInitialRestoration(
        _ input: MailboxScrollSurfaceRestorationInput,
        until token: MailboxScrollContextToken
    ) {
        pendingInitialRestoration = (token, input)
    }

    func consumeInitialRestoration(
        using token: MailboxScrollContextToken?,
        geometry: MailboxScrollGeometrySnapshot
    ) -> MailboxScrollSurfaceRestorationInput? {
        guard let token,
              let pendingInitialRestoration,
              pendingInitialRestoration.token == token,
              geometry.isReadyForRestoration
        else {
            return nil
        }
        self.pendingInitialRestoration = nil
        return pendingInitialRestoration.input
    }

    func correctionTargetY(
        currentContentOffsetY: Double,
        boundary: MailboxScrollCorrectionBoundary
    ) -> Double? {
        guard boundary == .scrollSettled,
              let adjustment = pendingViewportOffsetAdjustment
        else {
            return nil
        }
        pendingViewportOffsetAdjustment = nil
        return currentContentOffsetY - adjustment
    }
}

struct MailboxSettledAnchorFrame: Equatable {
    let request: MailboxSettledAnchorMeasurementRequest
    let frame: CGRect
}

struct SettledMailboxScrollAnchorMeasurement: ViewModifier {
    let id: String
    let request: MailboxSettledAnchorMeasurementRequest?
    let reportFrame: (
        MailboxSettledAnchorMeasurementRequest,
        CGRect
    ) -> Void

    @ViewBuilder
    func body(content: Content) -> some View {
        if let request, id == request.anchorID {
            content
                .id(id)
                .onGeometryChange(
                    for: MailboxSettledAnchorFrame.self
                ) { geometry in
                    MailboxSettledAnchorFrame(
                        request: request,
                        frame: geometry.frame(
                            in: .named("plainpost-mailbox-list-viewport")
                        )
                    )
                } action: { measurement in
                    reportFrame(
                        measurement.request,
                        measurement.frame
                    )
                }
        } else {
            content.id(id)
        }
    }
}

#if os(iOS)
private struct MailboxListHeader: View {
    let title: String

    var body: some View {
        Text(title)
            .font(PlainpostTokens.Typography.sheetTitle)
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .padding(.vertical, PlainpostTokens.Spacing.s)
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier("mailbox.list.header")
    }
}
#endif

/// A width kept by reference: setting it redraws nothing.
final class MailboxListWidthBox {
    var width: CGFloat = .greatestFiniteMagnitude
}

/// The column compares by what it shows, so a window update that changes none of it (Ask Mail
/// opening, a toolbar or inspector state) doesn't make its list diff every row again: with a
/// few hundred conversations that took 15 to 30 ms each time, several times per open.
/// Closures aren't compared; they reach state through shared storage, not values that go stale.
extension MailMessageListColumn: Equatable {
    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        MainActor.assumeIsolated {
            // What the column reads of the mailbox, not the open thread InboxViewModel's own
            // == also compares. Arrays with unchanged storage compare at once.
            lhs.viewModel.contentRevision == rhs.viewModel.contentRevision
                && lhs.viewModel.classicRows == rhs.viewModel.classicRows
                && lhs.viewModel.sentRows == rhs.viewModel.sentRows
                && lhs.viewModel.hasMoreRows == rhs.viewModel.hasMoreRows
                && lhs.viewModel.hasMoreSentRows == rhs.viewModel.hasMoreSentRows
                && lhs.destination == rhs.destination
                && lhs.searchQuery == rhs.searchQuery
                && lhs.selectedMessageID == rhs.selectedMessageID
                && lhs.mailActions === rhs.mailActions
                && lhs.labelActions === rhs.labelActions
                && lhs.quickActionFocus === rhs.quickActionFocus
                && lhs.isLoadingMore == rhs.isLoadingMore
                && lhs.olderMailFooter == rhs.olderMailFooter
                && lhs.olderMailTrigger == rhs.olderMailTrigger
                && lhs.disabledMailboxSync == rhs.disabledMailboxSync
                && lhs.activeContext == rhs.activeContext
                && lhs.emptyState == rhs.emptyState
                && lhs.inboxPlaceholder == rhs.inboxPlaceholder
                && lhs.mutedSenders == rhs.mutedSenders
                && lhs.keyRequest == rhs.keyRequest
                && lhs.selectedMessageIDs == rhs.selectedMessageIDs
        }
    }
}

struct MailMessageListColumn: View {
    @State private var widthClass: MailboxListWidthClass = .wide
    /// The list's own width, kept without redrawing the list each time it changes.
    @State private var listWidth = MailboxListWidthBox()
    /// The part of the list a panel over it covers (Ask Mail on the Mac): rows stay clear of it.
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset
    @Environment(\.mailboxRowsUncapped) private var rowsUncapped
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides
    #if os(macOS)
    @Environment(\.mailReplyDraftKeys) private var replyDraftKeys
    @Environment(\.mailAutoDraftKeys) private var autoDraftKeys
    @Environment(\.colorScheme) private var colorScheme
    /// What the date headers are counted from.
    @Environment(\.plainpostNow) private var plainpostNow
    @Environment(\.calendar) private var calendar
    @Environment(\.locale) private var locale
    #endif
    @State private var scrollPosition = ScrollPosition(idType: String.self)
    @State private var scrollRuntime: MailboxScrollRuntime
    @State private var restorationRuntime = MailboxScrollRestorationRuntime()
#if os(macOS)
    @State private var nativeScrollViewRuntime = MailboxNativeScrollViewRuntime()
    /// The list's table, made once with the column (a box, so a new column value made on
    /// every parent update doesn't make a table it then throws away).
    @State private var table = MacMailListTableBox()
    /// What the rows leave empty at their trailing side on a wide window, so a row is never
    /// wider than `MailboxListMetrics.maxRowWidth` (whole points; it changes only past the cap).
    @State private var rowWidthCapInset: CGFloat = 0
#endif
    @State private var settledAnchorMeasurementRequest:
        MailboxSettledAnchorMeasurementRequest?
    @State private var scrollContextToken: MailboxScrollContextToken?
    @State private var trackedListContext: MailboxListContext?

    let viewModel: InboxViewModel
    let destination: PlainpostDestination
    let searchQuery: String
    @Binding var selectedMessageID: String?
    @ObservedObject var mailActions: InboxMailActionViewModel
    let labelActions: MessageLabelActions
    let quickActionFocus: MailboxRowQuickActionFocusCoordinator
    let openLabelCommandCenter: (MessageRowModel) -> Void
    let performMessageAction: (InboxMailAction, String) -> Void
    let isLoadingMore: Bool
    let loadMore: () -> Void
    /// The footer about the list's older mail (scroll past the window), from the list's model; nil when the list
    /// has a next page or is whole. `loadOlderMail(force)` asks the model: false when the footer shows, true on a tap.
    let olderMailFooter: OlderMailFooter?
    /// What makes the footer ask again while it stays on screen (`OlderMailFooterView`).
    let olderMailTrigger: OlderMailFooterTrigger
    let loadOlderMail: (_ force: Bool) -> Void
    let disabledMailboxSync: DisabledMailboxSyncPresentation?
    let enableMailboxSync: () -> Void
    let activeContext: MailboxListContext
    let openMessage: (String, MailboxListContext) -> Void
    let reportOrderedScrollItems: ([MailboxScrollItem]) -> Void
    let reportScrollLocation: (MailboxListContext, MailboxScrollLocation) -> Void
    let resolveRestoration: (
        MailboxListContext,
        [MailboxScrollItem],
        [String],
        Bool
    ) -> MailboxScrollRestoration?
    /// Whether the list is scrolling: background mailbox reads wait until it stops.
    let reportScrolling: (Bool) -> Void
    /// What an empty list says instead of "No messages": the Done view's own empty state.
    let emptyState: MailboxUtilityState?
    /// The split Inbox's empty list: skeleton rows while the first sync runs, else "You're all
    /// done"; nil for every other list.
    let inboxPlaceholder: MailListInboxPlaceholder?
    /// The Muted view's senders, listed above its conversations, and what Unmute does for one.
    let mutedSenders: [MutedSender]
    let unmuteSender: (MutedSender) -> Void
    /// The Mac's single keys: J/K and ⌘↑/⌘↓ scroll their row into view, ↩ opens it.
    let keyRequest: MailboxListKeyRequest?
    /// The Mac's bulk selection: while it holds any row, every row shows its checkbox.
    let selectedMessageIDs: Set<String>
    /// ⌘-click toggles a row in or out of the selection, ⇧-click (`extending`) selects the
    /// range from the anchor; nil where the list has no bulk selection.
    let selectRow: ((_ messageID: String, _ extending: Bool) -> Void)?

    init(
        viewModel: InboxViewModel,
        destination: PlainpostDestination,
        searchQuery: String,
        selectedMessageID: Binding<String?>,
        mailActions: InboxMailActionViewModel,
        labelActions: MessageLabelActions = .preview(),
        quickActionFocus: MailboxRowQuickActionFocusCoordinator = .init(),
        openLabelCommandCenter: @escaping (MessageRowModel) -> Void = { _ in },
        performMessageAction: @escaping (InboxMailAction, String) -> Void,
        isLoadingMore: Bool,
        loadMore: @escaping () -> Void,
        olderMailFooter: OlderMailFooter? = nil,
        olderMailTrigger: OlderMailFooterTrigger = OlderMailFooterTrigger(),
        loadOlderMail: @escaping (_ force: Bool) -> Void = { _ in },
        disabledMailboxSync: DisabledMailboxSyncPresentation?,
        enableMailboxSync: @escaping () -> Void,
        activeContext: MailboxListContext = .mailbox(destination: .smartInbox),
        openMessage: @escaping (String, MailboxListContext) -> Void = { _, _ in },
        reportOrderedScrollItems: @escaping ([MailboxScrollItem]) -> Void = { _ in },
        reportScrollLocation: @escaping (
            MailboxListContext,
            MailboxScrollLocation
        ) -> Void = { _, _ in },
        resolveRestoration: @escaping (
            MailboxListContext,
            [MailboxScrollItem],
            [String],
            Bool
        ) -> MailboxScrollRestoration? = { _, _, _, _ in nil },
        reportScrolling: @escaping (Bool) -> Void = { _ in },
        scrollRuntime: MailboxScrollRuntime? = nil,
        emptyState: MailboxUtilityState? = nil,
        inboxPlaceholder: MailListInboxPlaceholder? = nil,
        mutedSenders: [MutedSender] = [],
        unmuteSender: @escaping (MutedSender) -> Void = { _ in },
        keyRequest: MailboxListKeyRequest? = nil,
        selectedMessageIDs: Set<String> = [],
        selectRow: ((String, Bool) -> Void)? = nil
    ) {
        self.viewModel = viewModel
        self.destination = destination
        self.searchQuery = searchQuery
        self._selectedMessageID = selectedMessageID
        self.mailActions = mailActions
        self.labelActions = labelActions
        self.quickActionFocus = quickActionFocus
        self.openLabelCommandCenter = openLabelCommandCenter
        self.performMessageAction = performMessageAction
        self.isLoadingMore = isLoadingMore
        self.loadMore = loadMore
        self.olderMailFooter = olderMailFooter
        self.olderMailTrigger = olderMailTrigger
        self.loadOlderMail = loadOlderMail
        self.disabledMailboxSync = disabledMailboxSync
        self.enableMailboxSync = enableMailboxSync
        self.activeContext = activeContext
        self.openMessage = openMessage
        self.reportOrderedScrollItems = reportOrderedScrollItems
        self.reportScrollLocation = reportScrollLocation
        self.resolveRestoration = resolveRestoration
        self.reportScrolling = reportScrolling
        self.emptyState = emptyState
        self.inboxPlaceholder = inboxPlaceholder
        self.mutedSenders = mutedSenders
        self.unmuteSender = unmuteSender
        self.keyRequest = keyRequest
        self.selectedMessageIDs = selectedMessageIDs
        self.selectRow = selectRow
        self._scrollRuntime = State(
            initialValue: scrollRuntime ?? MailboxScrollRuntime()
        )
    }

    private var rows: [MessageRowModel] {
        viewModel.rows(for: destination, matching: searchQuery)
    }

    var headerPresentation: MailboxHeaderPresentation {
        MailboxHeaderPresentation.make(title: destination.title, availableRows: rows)
    }

    var paginationFooterPresentation: InboxPaginationFooterPresentation {
        InboxPaginationFooterPresentation.make(
            hasMoreRows: destination == .sent ? viewModel.hasMoreSentRows : viewModel.hasMoreRows,
            isLoadingMore: isLoadingMore,
            isMailboxSyncDisabled: disabledMailboxSync != nil
        )
    }

    var body: some View {
        VStack(spacing: 0) {
            if destination.showsThreadReader {
                #if os(iOS)
                MailboxListHeader(title: destination.title)
                #endif
                Group {
                    listSurface
                    .onAppear {
                        handleOrderedItems(
                            activeContext,
                            flatScrollItems,
                            rows.map(\.id)
                        )
                    }
                    .onChange(of: rows.map(\.id)) { _, _ in
                        #if os(macOS)
                        MailPerfProbe.listRowsChanged()
                        #endif
                        handleOrderedItems(
                            activeContext,
                            flatScrollItems,
                            rows.map(\.id)
                        )
                    }
                    .onChange(of: activeContext) { _, _ in
                        handleOrderedItems(
                            activeContext,
                            flatScrollItems,
                            rows.map(\.id)
                        )
                    }
                }
                .listStyle(.inset)
                .overlay {
                    if let disabledMailboxSync {
                        EmptyState(disabledMailboxSync.title, systemImage: destination.systemImage,
                                       message: disabledMailboxSync.detail, tint: MailEmptyStateTint.neutral) {
                            Button(
                                disabledMailboxSync.isEnabling
                                    ? "Starting sync…"
                                    : disabledMailboxSync.actionTitle,
                                action: enableMailboxSync
                            )
                            .buttonStyle(.plainpost(.primary))
                            .disabled(disabledMailboxSync.isEnabling)
                        }
                        .mailboxEmptyStateFrame()
                    } else if rows.isEmpty && mutedSenders.isEmpty && shownOlderMailFooter == nil,
                              let inboxPlaceholder,
                              searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                        switch inboxPlaceholder {
                        case .skeleton:
                            MailListSkeletonRows()
                        case .loading:
                            Color.clear
                        case .allDone(let splitTitle):
                            MailListEmptyState(splitTitle: splitTitle)
                        }
                    } else if rows.isEmpty && mutedSenders.isEmpty && shownOlderMailFooter == nil,
                              let emptyState, searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                        EmptyState(emptyState.title, systemImage: emptyState.symbol, message: emptyState.detail)
                            .mailboxEmptyStateFrame()
                    } else if rows.isEmpty && mutedSenders.isEmpty && shownOlderMailFooter == nil {
                        let searching = !searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                        EmptyState(
                            searching ? "No Results" : "No Messages",
                            systemImage: searching ? "magnifyingglass" : "tray",
                            message: searching
                                ? "Try another sender, subject, or phrase."
                                : "Messages appear here after your next inbox sync.",
                            tint: searching ? MailEmptyStateTint.neutral : MailEmptyStateTint.mail
                        )
                        .mailboxEmptyStateFrame()
                    }
                }
                #if os(macOS)
                .onMoveCommand(perform: moveKeyboardSelection)
                #endif
                .onKeyPress(.return) {
                    guard let selectedMessageID,
                          scrollRuntime.orderedMessageIDs.contains(selectedMessageID)
                    else {
                        return .ignored
                    }
                    persistScrollLocation(
                        for: activeContext,
                        reason: .navigationBoundary
                    )
                    openMessage(selectedMessageID, activeContext)
                    return .handled
                }
            } else {
                EmptyState(destination.utilityState.title, systemImage: destination.utilityState.symbol,
                               message: destination.utilityState.detail)
                    .mailboxEmptyStateFrame()
            }
        }
        .mailboxCanvas()
        // A list that goes away mid-scroll never reports that it stopped.
        .onDisappear { reportScrolling(false) }
        .onChange(of: keyRequest) { _, request in
            guard let request else { return }
            if request.opens {
                // As Return on the list itself does.
                guard scrollRuntime.orderedMessageIDs.contains(request.messageID) else { return }
                persistScrollLocation(for: activeContext, reason: .navigationBoundary)
                openMessage(request.messageID, activeContext)
            } else {
                #if os(macOS)
                table.controller.reveal(request.messageID)
                #else
                scrollPosition.scrollTo(id: MailboxScrollID.message(request.messageID))
                #endif
            }
        }
        .onGeometryChange(for: CGFloat.self) { geometry in
            geometry.size.width
        } action: { width in
            listWidth.width = width
            updateWidthClass()
        }
        .onChange(of: overlayInset) { _, _ in updateWidthClass() }
        .onChange(of: rowsUncapped) { _, _ in updateWidthClass() }
    }

    #if os(macOS)
    /// Where the rows stop at their trailing side: clear of a panel over the list, and no wider
    /// than `MailboxListMetrics.maxRowWidth`.
    private var rowTrailingInset: CGFloat { overlayInset + rowWidthCapInset }
    #endif

    /// The layout for the width the rows have: the list's, less what a panel over it covers.
    private func updateWidthClass() {
        #if os(macOS)
        let capInset = MailboxListMetrics.rowWidthCapInset(
            rowsWidth: listWidth.width - overlayInset - 2 * MacMailRowNativePainter.rowInset,
            uncapped: rowsUncapped
        )
        if capInset != rowWidthCapInset { rowWidthCapInset = capInset }
        #endif
        let newClass = MailboxListWidthClass.resolve(availableWidth: listWidth.width - overlayInset)
        guard newClass != widthClass else { return }
        widthClass = newClass
        remeasureRowsAfterWidthClassChange()
    }

    /// A new width class (Ask Mail opening or closing beside the list) changes every row's
    /// height, and AppKit kept the old height for rows it had laid out, clipping them. Once the
    /// resize is over, the table measures the rows on screen again; the rest are measured as
    /// they scroll in. Making the list afresh instead crashed SwiftUI mid-resize.
    private func remeasureRowsAfterWidthClassChange() {
        #if os(macOS)
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.35) { [nativeScrollViewRuntime] in
            nativeScrollViewRuntime.remeasureVisibleRows()
        }
        #endif
    }

    private var flatScrollItems: [MailboxScrollItem] {
        MailboxScrollItemFactory.flat(messageIDs: rows.map(\.id))
    }

    private func trackedScrollSurface<Content: View>(_ content: Content) -> some View {
        let callbackToken = scrollContextToken
        #if os(macOS)
        let content = content.hidesNativeSelectionHighlight()
        #endif
        return content
            .scrollTargetLayout()
            .scrollPosition($scrollPosition)
            .coordinateSpace(.named("plainpost-mailbox-list-viewport"))
            .onScrollTargetVisibilityChange(
                idType: String.self,
                threshold: 0.01
            ) { visibleIDs in
                guard let callbackToken else { return }
                handleVisibleIDs(
                    visibleIDs,
                    using: callbackToken
                )
            }
            .onScrollGeometryChange(
                for: MailboxScrollGeometrySnapshot.self
            ) { geometry in
                MailboxScrollGeometrySnapshot(
                    contentOffsetY: geometry.contentOffset.y,
                    contentHeight: geometry.contentSize.height,
                    containerHeight: geometry.containerSize.height,
                    topContentInset: geometry.contentInsets.top
                )
            } action: { _, newGeometry in
                guard let callbackToken else { return }
                handleScrollGeometry(
                    newGeometry,
                    using: callbackToken
                )
            }
            .onScrollPhaseChange { _, newPhase in
                guard let callbackToken else { return }
                handleScrollPhase(
                    newPhase,
                    using: callbackToken
                )
            }
            .id(callbackToken)
            .background {
#if os(macOS)
                if let callbackToken {
                    MailboxNativeScrollViewReader { scrollView in
                        nativeScrollViewRuntime.install(
                            scrollView,
                            using: callbackToken
                        )
                    }
                }
#endif
            }
            .mailboxListCanvas()
    }

    private func handleOrderedItems(
        _ context: MailboxListContext,
        _ orderedScrollItems: [MailboxScrollItem],
        _ orderedMessageIDs: [String]
    ) {
        let contextChanged = trackedListContext != context
        let installsNewSurface = contextChanged
            || scrollContextToken == nil
            || scrollRuntime.installedScrollContextToken
                != scrollContextToken
        let itemsUpdatePlan = scrollRuntime.orderedItemsUpdatePlan(
            to: orderedScrollItems
        )
        let isRefresh = !installsNewSurface
            && itemsUpdatePlan.requestsRestoration

        trackedListContext = context
        let contextToken: MailboxScrollContextToken
        if installsNewSurface {
            contextToken = scrollRuntime.installScrollContext(context)
            scrollContextToken = contextToken
            restorationRuntime.clearViewportOffsetAdjustment()
            settledAnchorMeasurementRequest = nil
        } else if itemsUpdatePlan.capturesCurrentLocation {
            contextToken = scrollContextToken!
            persistScrollLocation(
                for: context,
                reason: .navigationBoundary
            )
        } else {
            contextToken = scrollContextToken!
        }
        let deferredMeasurementRequest:
            MailboxSettledAnchorMeasurementRequest?
        if installsNewSurface {
            scrollRuntime.updateOrderedItems(orderedScrollItems)
            deferredMeasurementRequest = nil
        } else {
            deferredMeasurementRequest =
                scrollRuntime.applyOrderedItemsUpdate(
                    orderedScrollItems,
                    plan: itemsUpdatePlan,
                    using: contextToken
                )
        }
        reportOrderedScrollItems(orderedScrollItems)
        if let deferredMeasurementRequest {
            settledAnchorMeasurementRequest = deferredMeasurementRequest
        }

        if installsNewSurface {
            #if os(macOS)
            // The table is there already: the restoration waits only for its rows.
            if let restoration = resolveRestoration(context, orderedScrollItems, orderedMessageIDs, false) {
                apply(restoration)
            }
            return
            #endif
            restorationRuntime.deferInitialRestoration(
                MailboxScrollSurfaceRestorationInput(
                    context: context,
                    orderedItems: orderedScrollItems,
                    orderedMessageIDs: orderedMessageIDs
                ),
                until: contextToken
            )
            return
        }
        guard itemsUpdatePlan.requestsRestoration else { return }
        guard let restoration = resolveRestoration(
            context,
            orderedScrollItems,
            orderedMessageIDs,
            isRefresh
        ) else {
            return
        }
        apply(restoration)
    }

    private func applyInitialRestorationIfReady(
        using contextToken: MailboxScrollContextToken?,
        geometry: MailboxScrollGeometrySnapshot
    ) -> Bool {
        guard let contextToken,
              let input = restorationRuntime.consumeInitialRestoration(
            using: contextToken,
            geometry: geometry
        ) else {
            return false
        }
        Task { @MainActor in
            await Task.yield()
            guard scrollContextToken == contextToken,
                  scrollRuntime.installedScrollContextToken == contextToken,
                  let restoration = resolveRestoration(
                    input.context,
                    input.orderedItems,
                    input.orderedMessageIDs,
                    false
                  )
            else {
                return
            }
            apply(restoration)
        }
        return true
    }

    private func apply(_ restoration: MailboxScrollRestoration) {
        switch restoration {
        case let .exact(contentOffsetY, selectedID):
            selectedMessageID = selectedID
            restorationRuntime.clearViewportOffsetAdjustment()
#if os(macOS)
            table.controller.scroll(toOffset: CGFloat(contentOffsetY), expecting: scrollRuntime.orderedMessageIDs)
#else
            scrollPosition.scrollTo(y: CGFloat(contentOffsetY))
#endif
        case let .anchor(id, viewportOffset, selectedID):
            selectedMessageID = selectedID
#if os(macOS)
            table.controller.scroll(
                toRow: MailboxScrollRuntime.messageID(from: id) ?? id,
                viewportOffset: CGFloat(viewportOffset),
                expecting: scrollRuntime.orderedMessageIDs
            )
#else
            scrollPosition.scrollTo(id: id, anchor: .top)
            restorationRuntime.scheduleViewportOffsetAdjustment(
                viewportOffset
            )
#endif
        case let .top(selectedID):
            selectedMessageID = selectedID
            restorationRuntime.clearViewportOffsetAdjustment()
#if os(macOS)
            table.controller.scroll(toOffset: 0, expecting: scrollRuntime.orderedMessageIDs)
#else
            scrollPosition.scrollTo(edge: .top)
#endif
        }
    }

    private func handleScrollGeometry(
        _ geometry: MailboxScrollGeometrySnapshot,
        using contextToken: MailboxScrollContextToken
    ) {
        if applyInitialRestorationIfReady(
            using: contextToken,
            geometry: geometry
        ) {
            return
        }
        _ = scrollRuntime.updateContentOffset(
            Double(geometry.contentOffsetY),
            using: contextToken
        )
    }

    private func handleVisibleIDs(
        _ ids: [String],
        using contextToken: MailboxScrollContextToken
    ) {
        guard let update = scrollRuntime.updateVisibleIDs(
            ids,
            using: contextToken
        ) else {
            return
        }
        guard update.topChanged,
              scrollRuntime.scrollActivity == .idle
        else {
            return
        }
        settledAnchorMeasurementRequest = update.measurementRequest
    }

    private func handleScrollPhase(
        _ phase: ScrollPhase,
        using contextToken: MailboxScrollContextToken
    ) {
        guard scrollRuntime.updateScrollActivity(
            phase == .idle ? .idle : .active,
            using: contextToken
        ) else {
            return
        }
        reportScrolling(phase != .idle)
        guard phase == .idle else {
            settledAnchorMeasurementRequest = nil
            return
        }
        if let correctionTargetY = restorationRuntime.correctionTargetY(
            currentContentOffsetY: scrollRuntime.contentOffsetY,
            boundary: .scrollSettled
        ) {
            scrollPosition.scrollTo(y: CGFloat(correctionTargetY))
        }
        settledAnchorMeasurementRequest =
            scrollRuntime.requestSettledAnchorMeasurement(
                using: contextToken
            )
    }

    private func handleSettledAnchorFrame(
        _ request: MailboxSettledAnchorMeasurementRequest,
        _ frame: CGRect,
        using contextToken: MailboxScrollContextToken
    ) {
        let result = captureSettledMailboxScrollLocation(
            runtime: scrollRuntime,
            request: request,
            contextToken: contextToken,
            anchorViewportOffset: Double(frame.minY),
            selectedMessageID: selectedMessageID
        )
        switch result {
        case let .accepted(location):
            settledAnchorMeasurementRequest = nil
            if let location {
                reportScrollLocation(activeContext, location)
            }
        case let .rejected(replacementRequest):
            settledAnchorMeasurementRequest = replacementRequest
        }
    }

    private func persistScrollLocation(
        for context: MailboxListContext,
        reason: MailboxScrollCaptureReason
    ) {
        guard let location = scrollRuntime.capture(
            reason: reason,
            selectedMessageID: selectedMessageID
        ) else {
            return
        }
        reportScrollLocation(context, location)
    }

    #if os(macOS)
    private func moveKeyboardSelection(_ direction: MoveCommandDirection) {
        let mapped: MailboxRowMoveDirection?
        switch direction {
        case .up:
            mapped = .up
        case .down:
            mapped = .down
        default:
            mapped = nil
        }
        guard let mapped else { return }
        selectedMessageID = MailboxRowKeyboardNavigation.nextID(
            current: selectedMessageID,
            direction: mapped,
            orderedIDs: scrollRuntime.orderedMessageIDs
        )
    }
    #endif

    @ViewBuilder
    private var listSurface: some View {
        #if os(macOS)
        macListTable
        #else
        trackedScrollSurface(
            List(selection: $selectedMessageID) {
                MutedSendersSection(senders: mutedSenders, unmute: unmuteSender)
                ForEach(rows) { row in
                    nativeMessageRow(row)
                }
                paginationFooter
                olderMailFooterRow
            }
        )
        #endif
    }

    #if os(macOS)
    /// The list's rows for its table: the muted senders, the messages under their date headers
    /// (`MailListDateGrouping`), the "Loading more" footer.
    private var tableItems: [MacMailListItem] {
        var items: [MacMailListItem] = []
        if !mutedSenders.isEmpty {
            items.append(MacMailListItem(id: "muted-header", kind: .mutedHeader, height: 30))
            items += mutedSenders.map { MacMailListItem(id: "muted-\($0.id)", kind: .mutedSender($0), height: 32) }
        }
        let height = MailboxListMetrics.resolve(widthClass).fixedRowHeight
        let ticking = !selectedMessageIDs.isEmpty
        let sections = MailListDateGrouping.sections(rows, now: plainpostNow(), calendar: calendar, locale: locale)
        for section in sections {
            if let title = section.title {
                items.append(MacMailListItem(
                    id: section.id, kind: .dateHeader(title),
                    height: MailListDateHeaderMetrics.height(isFirst: items.isEmpty), look: rowTrailingInset
                ))
            }
            items += section.rows.map { row in
                MacMailListItem(
                    id: row.id, kind: .message(row), height: height,
                    look: [AnyHashable(row.id == selectedMessageID), selectedMessageIDs.contains(row.id), ticking, widthClass, rowTrailingInset,
                           mailActions.isPending(messageID: row.id)]
                )
            }
        }
        let footer = paginationFooterPresentation
        if footer.isVisible {
            items.append(MacMailListItem(id: "pagination-footer", kind: .footer, height: 44, look: footer.label))
        } else if let olderMailFooter = shownOlderMailFooter {
            items.append(MacMailListItem(
                id: Self.olderMailFooterID, kind: .footer, height: 52, look: [AnyHashable(olderMailFooter), olderMailTrigger]
            ))
        }
        return items
    }

    private var macListTable: some View {
        let token = scrollContextToken
        return MacMailListTable(
            controller: table.controller,
            items: tableItems,
            environmentKey: [AnyHashable(replyDraftKeys), autoDraftKeys, colorScheme, rowTrailingInset, activeContext,
                             previewOverrides.suppressesRowHover],
            cell: { item in tableCell(item) },
            onScroll: { report in
                guard let token else { return }
                scrollRuntime.updateContentOffset(report.contentOffsetY, using: token)
                _ = scrollRuntime.updateVisibleIDs(report.topVisibleID.map { [MailboxScrollID.message($0)] } ?? [], using: token)
            },
            onScrollActivity: { active in
                guard let token,
                      scrollRuntime.updateScrollActivity(active ? .active : .idle, using: token) else { return }
                reportScrolling(active)
                guard !active, let request = scrollRuntime.requestSettledAnchorMeasurement(using: token) else { return }
                let report = table.controller.currentReport()
                handleSettledAnchorFrame(
                    request,
                    CGRect(x: 0, y: report.topViewportOffset, width: 0, height: 0),
                    using: token
                )
            },
            onMove: { direction in
                selectedMessageID = MailboxRowKeyboardNavigation.nextID(
                    current: selectedMessageID, direction: direction, orderedIDs: scrollRuntime.orderedMessageIDs
                )
                if let selectedMessageID { table.controller.reveal(selectedMessageID) }
            },
            onReturn: {
                guard let selectedMessageID, scrollRuntime.orderedMessageIDs.contains(selectedMessageID) else { return false }
                persistScrollLocation(for: activeContext, reason: .navigationBoundary)
                openMessage(selectedMessageID, activeContext)
                return true
            },
            selectedID: selectedMessageID,
            onSelect: { selectedMessageID = $0 },
            onActivate: { id, flags in
                switch MailRowClick.resolve(command: flags.contains(.command), shift: flags.contains(.shift), selects: selectRow != nil) {
                case .toggle: selectRow?(id, false)
                case .extend: selectRow?(id, true)
                case .open:
                    selectedMessageID = id
                    persistScrollLocation(for: activeContext, reason: .navigationBoundary)
                    openMessage(id, activeContext)
                }
            },
            accessibility: { item in
                if case .dateHeader(let title) = item.kind { return (title, "") }
                guard case .message(let row) = item.kind else { return nil }
                let presentation = MessageRowPersistentAccessibilityPresentation.resolve(
                    row: row,
                    senderIdentity: MailSenderIdentity(sender: row.sender, displayName: row.senderDisplayName),
                    selected: row.id == selectedMessageID,
                    replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys
                )
                return (presentation.label, presentation.value)
            },
            nativeLook: { item in
                guard case .message(let row) = item.kind,
                      MacMailRowNativePainter.canDraw(row, widthClass: widthClass, ticking: !selectedMessageIDs.isEmpty,
                                                      replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys)
                else { return nil }
                let selected = row.id == selectedMessageID
                // At rest, the selected row too: the actions come under the pointer (the table
                // draws the hovered row with them) or when the keyboard asks for them (live).
                return MacMailRowNativePainter.Look(
                    selected: selected, inSelection: selectedMessageIDs.contains(row.id),
                    overlayInset: rowTrailingInset, readStateDisabled: mailActions.isPending(messageID: row.id)
                )
            },
            quickActionFocus: quickActionFocus,
            headerOverlayInset: rowTrailingInset,
            hoverSuppressed: previewOverrides.suppressesRowHover
        )
        .accessibilityIdentifier("mailbox.list")
    }

    @MainActor
    private func tableCell(_ item: MacMailListItem) -> AnyView {
        switch item.kind {
        case .mutedHeader:
            return AnyView(
                Text("Muted senders")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
                    .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottomLeading)
                    .padding(.horizontal, PlainpostTokens.Spacing.m)
                    .padding(.bottom, PlainpostTokens.Spacing.xs)
            )
        case .mutedSender(let sender):
            return AnyView(MutedSenderRow(sender: sender, unmute: unmuteSender).padding(.trailing, rowTrailingInset))
        case .message(let row):
            // The inset list's margins, which the rows' fills and selection bar sit inside.
            return AnyView(nativeMessageRowContent(row).padding(.horizontal, 9).padding(.trailing, rowTrailingInset))
        case .dateHeader(let title):
            // Painted natively (`MacMailRowNativePainter.paintHeader`); this is the same header.
            return AnyView(MailListDateHeader(title: title).padding(.horizontal, 9).padding(.trailing, rowTrailingInset))
        case .footer where item.id == Self.olderMailFooterID:
            return AnyView(olderMailFooterRow.padding(.trailing, rowTrailingInset))
        case .footer:
            return AnyView(paginationFooter)
        }
    }
    #endif

    /// A message row as the list shows it, without the `List`'s own modifiers.
    private func nativeMessageRowContent(_ row: MessageRowModel) -> MailMessageListRow {
        MailMessageListRow(
            row: row,
            selected: row.id == selectedMessageID,
            widthClass: widthClass,
            mailActions: mailActions,
            labelActions: labelActions,
            quickActionFocus: quickActionFocus,
            openMessage: { messageID in
                selectedMessageID = messageID
                persistScrollLocation(
                    for: activeContext,
                    reason: .navigationBoundary
                )
                openMessage(messageID, activeContext)
            },
            openLabelCommandCenter: openLabelCommandCenter,
            performMessageAction: performMessageAction,
            check: MailRowCheck.bulkSelection(row.id, selectedIDs: selectedMessageIDs, selectRow: selectRow),
            inSelection: selectedMessageIDs.contains(row.id),
            selectRow: selectRow
        )
    }

    private func nativeMessageRow(_ row: MessageRowModel) -> some View {
        let scrollID = MailboxScrollID.message(row.id)
        let callbackToken = scrollContextToken
        let inSelection = selectedMessageIDs.contains(row.id)
        return MailMessageListRow(
            row: row,
            selected: row.id == selectedMessageID,
            widthClass: widthClass,
            mailActions: mailActions,
            labelActions: labelActions,
            quickActionFocus: quickActionFocus,
            openMessage: { messageID in
                selectedMessageID = messageID
                persistScrollLocation(
                    for: activeContext,
                    reason: .navigationBoundary
                )
                openMessage(messageID, activeContext)
            },
            openLabelCommandCenter: openLabelCommandCenter,
            performMessageAction: performMessageAction,
            check: MailRowCheck.bulkSelection(row.id, selectedIDs: selectedMessageIDs, selectRow: selectRow),
            inSelection: inSelection,
            selectRow: selectRow
        )
        #if os(macOS)
        .listRowInsets(EdgeInsets())
        .listRowBackground(Color.clear)
        .listRowSeparator(.hidden)
        #endif
        .padding(.trailing, overlayInset)
        .tag(row.id)
        .id(scrollID)
        .modifier(
            SettledMailboxScrollAnchorMeasurement(
                id: scrollID,
                request: settledAnchorMeasurementRequest,
                reportFrame: { request, frame in
                    guard let callbackToken else { return }
                    handleSettledAnchorFrame(
                        request,
                        frame,
                        using: callbackToken
                    )
                }
            )
        )
    }

    private static let olderMailFooterID = "older-mail-footer"

    /// The older-mail footer, under the last row once the list has no next page; not over a search's rows.
    private var shownOlderMailFooter: OlderMailFooter? {
        guard !paginationFooterPresentation.isVisible, disabledMailboxSync == nil,
              searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return nil }
        return olderMailFooter
    }

    @ViewBuilder
    private var olderMailFooterRow: some View {
        if let footer = shownOlderMailFooter {
            OlderMailFooterView(footer: footer, trigger: olderMailTrigger, load: loadOlderMail)
        }
    }

    @ViewBuilder
    private var paginationFooter: some View {
        let footer = paginationFooterPresentation
        if footer.isVisible {
            LoadingRow(footer.label)
                .frame(maxWidth: .infinity)
                .padding(.vertical, PlainpostTokens.Spacing.m)
                .onAppear(perform: loadMore)
        }
    }

}

enum MessageRowContextMenuAction: String, CaseIterable, Equatable, Identifiable, Sendable {
    case archive
    /// Back to the account's Inbox; shown only for a row the environment's `mailRowMenuActions.notDone`
    /// answers (Done rows listed in the Done view).
    case notDone
    case readState
    case flag
    case snooze
    case move
    case labels
    case spam
    case separator
    case delete

    var id: String { rawValue }

    /// The entries whose label doesn't follow the row's state: Done (Archive on iOS) and
    /// Not done. Nil for the rest.
    var title: String? {
        switch self {
        case .archive:
            "Done"
        case .notDone: "Not done"
        default: nil
        }
    }

    var systemImage: String? {
        switch self {
        case .archive:
            #if os(macOS)
            "checkmark.circle"
            #else
            "archivebox"
            #endif
        case .notDone: "tray.and.arrow.up"
        default: nil
        }
    }
}

struct MessageRowActionSurface: Equatable, Sendable {
    let contextMenuActions: [MessageRowContextMenuAction]

    static let standard = MessageRowActionSurface(
        contextMenuActions: [.archive, .notDone, .readState, .flag, .snooze, .move, .labels, .spam, .separator, .delete]
    )
}

struct MessageRowPersistentAccessibilityPresentation: Equatable, Sendable {
    let label: String
    let value: String

    /// The row's name, and the value both apps read (`MailRowContent.accessibilityValue`).
    @MainActor
    static func resolve(
        row: MessageRowModel,
        senderIdentity: MailSenderIdentity,
        selected: Bool,
        replyDraftKeys: Set<String> = [],
        autoDraftKeys: Set<String> = []
    ) -> Self {
        Self(
            label: "\(senderIdentity.displayName), \(row.subject)",
            value: MailRowContent.conversation(row, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys)
                .accessibilityValue(selected: selected)
        )
    }
}

struct MailboxRowTrailingMetadataPresentation: Equatable, Sendable {
    let signals: SmartInboxSignalSet
    let isPinned: Bool
    var isFlagged = false
    var isReturnedReminder = false
    /// When the reminder came back, for the row's reminder chip (`ReminderRowMark`); nil for none.
    var reminderLabel: String?
    let threadMessageCount: Int?
    let dateLabel: String
    let showsQuickActions: Bool
}

enum MailboxRowAccessibilityHierarchy: Equatable, Sendable {
    case containActionControls

    var childBehavior: AccessibilityChildBehavior {
        .contain
    }
}

enum MailboxRowControlPresentation: Equatable, Sendable {
    case siblingActivationAndQuickActions
    case siblingActivationReadStateAndQuickActions

    var supportsKeyboardActivation: Bool { true }
    var quickActionsAreKeyboardReachable: Bool { true }
    var preservesNativeContextMenu: Bool { true }
    var hasNestedButtons: Bool { false }
    var usesParentTapGesture: Bool { false }
    var accessibilityHint: String { "Open message" }
}

enum MailboxRowForegroundRole: Equatable, Sendable {
    case adaptivePrimary
    case adaptiveSecondary
    case accent
    case warning

    var color: Color {
        switch self {
        case .adaptivePrimary:
            PlainpostTokens.Palette.primaryText
        case .adaptiveSecondary:
            PlainpostTokens.Palette.secondaryText
        case .accent:
            PlainpostTokens.Palette.accent
        case .warning:
            PlainpostTokens.Palette.statusWarning
        }
    }
}

struct MailboxRowForegroundPresentation: Equatable, Sendable {
    let primary: MailboxRowForegroundRole
    let secondary: MailboxRowForegroundRole
    let unread: MailboxRowForegroundRole
    let pinned: MailboxRowForegroundRole
    let preservesSemanticSignalColors: Bool

    private static let standard = Self(
        primary: .adaptivePrimary,
        secondary: .adaptiveSecondary,
        unread: .accent,
        pinned: .warning,
        preservesSemanticSignalColors: true
    )
    private static let softSelection = Self(
        primary: .adaptivePrimary,
        secondary: .adaptiveSecondary,
        unread: .accent,
        pinned: .warning,
        preservesSemanticSignalColors: true
    )

    static func resolve(selected: Bool) -> Self {
        selected ? softSelection : standard
    }
}

enum MailboxRowQuickAction: String, CaseIterable, Hashable, Identifiable, Sendable {
    case archive
    case labels
    case delete

    var id: String { rawValue }

    func accessibilityLabel(hasEffectiveLabels: Bool) -> String {
        switch self {
        case .archive:
            "Done"
        case .labels:
            hasEffectiveLabels ? "Add or remove labels" : "Add a label"
        case .delete:
            "Delete"
        }
    }
}

enum MessageLabelMenuControl: Equatable, Identifiable, Sendable {
    case loading
    case retry
    case empty
    case item(MessageLabelMenuItem)

    var id: String {
        switch self {
        case .loading:
            "status-loading"
        case .retry:
            "action-retry"
        case .empty:
            "status-empty"
        case .item(let item):
            "label-\(item.id)"
        }
    }

    var title: String {
        switch self {
        case .loading:
            "Loading labels…"
        case .retry:
            "Retry Loading Labels"
        case .empty:
            "No labels available"
        case .item(let item):
            item.title
        }
    }

    var systemImage: String? {
        switch self {
        case .retry:
            "arrow.clockwise"
        case .loading, .empty, .item:
            nil
        }
    }
}

extension EnvironmentValues {
    /// The list rows' Move to, Spam, Not done and Unmute; nil offers none of them.
    @Entry var mailRowMenuActions: MailRowMenuActions? = nil
    /// Remind Me… for listed messages; nil hides the item.
    @Entry var mailSnoozeActions: MailSnoozeRowActions? = nil
}

/// The list rows' menu items that read the window's state, as one object that stays the same between updates. A
/// closure in the environment is a new value on every update, so SwiftUI revisited every view under the window's root
/// on each change of it: 12-20 ms a pass on the Mac with 2,000 rows, several passes per archive (#47). The root
/// hands it its current closures as it updates (`connected`); the rows call through it.
@MainActor
final class MailRowMenuActions {
    /// The folders a listed message can move to (its account's, minus the one shown).
    private(set) var moveDestinations: @MainActor (String) -> [MailFolderRef] = { _ in [] }
    /// Mark as Spam or Not Spam for a listed message; nil hides the item.
    private(set) var spamAction: @MainActor (String) -> SpamRowAction? = { _ in nil }
    /// Not done for a list row: runs the move back to its account's Inbox (tagged Not done for
    /// its toast), or nil where the row isn't a Done row in the Done view.
    private(set) var notDone: @MainActor (String) -> (@MainActor () -> Void)? = { _ in nil }
    /// Unmute for a list row of the Muted view: runs it, or nil where the row isn't muted.
    private(set) var unmute: @MainActor (String) -> (@MainActor () -> Void)? = { _ in nil }

    /// Takes the window's current closures and returns itself, the same object, for the environment.
    func connected(
        moveDestinations: @escaping @MainActor (String) -> [MailFolderRef],
        spamAction: @escaping @MainActor (String) -> SpamRowAction?,
        notDone: (@MainActor (String) -> (@MainActor () -> Void)?)? = nil,
        unmute: (@MainActor (String) -> (@MainActor () -> Void)?)? = nil
    ) -> MailRowMenuActions {
        self.moveDestinations = moveDestinations
        self.spamAction = spamAction
        self.notDone = notDone ?? { _ in nil }
        self.unmute = unmute ?? { _ in nil }
        return self
    }
}

/// The list rows' Remind Me…, from the session: the entry to show, and what asks for its time. One per session, so
/// the environment value stays the same object between updates.
@MainActor
final class MailSnoozeRowActions {
    private weak var session: MailSession?

    init(session: MailSession) {
        self.session = session
    }

    func entry(for row: MessageRowModel) -> MessageMenuEntry? { session?.snoozeRowEntry(for: row) }
    func request(_ row: MessageRowModel) { session?.requestSnooze(for: row) }
    #if os(macOS)
    var anchors: RemindMeAnchors? { session?.snoozedMail?.remindMeAnchors }
    #endif
}

/// A mail row's text, inside the row's fixed height. Wide: one line, the sender column then
/// subject and preview. Narrow, on the Mac: two lines, the sender and signals, then subject and
/// preview run on as one line of text. On the iPad: the sender, the subject, then up to two lines
/// of preview, the read dot centred on the sender's line.
struct MailboxRowLines: View {
    let row: MessageRowModel
    let senderIdentity: MailSenderIdentity
    let widthClass: MailboxListWidthClass
    let signals: SmartInboxSignalSet
    let selected: Bool
    let showsReadState: Bool
    /// A returned reminder's mark (`ReminderRowMark`), which the Mac's wide row sets at the end
    /// of the label chips' slot (`MailboxRowReminderPlacement`).
    var reminderLabel: String? = nil
    @Environment(\.mailReplyDraftKeys) private var replyDraftKeys
    @Environment(\.mailAutoDraftKeys) private var autoDraftKeys

    private var metrics: MailboxListMetrics { MailboxListMetrics.resolve(widthClass) }

    /// The thread's message count beside the sender, past one.
    private var threadCount: Int? { row.threadMessageCount > 1 ? row.threadMessageCount : nil }

    /// "Draft" or "Auto Draft" before the subject, as the iPhone's row shows it
    /// (`MailRowContent.draftMarker`).
    @ViewBuilder
    private var draftMarker: some View {
        if let marker = MailRowContent.draftMarker(for: row, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys) {
            Text(marker.title)
                .font(PlainpostTokens.Typography.footnote.weight(.semibold))
                .foregroundStyle(selected ? foregroundPresentation.primary.color : PlainpostTokens.Palette.accent)
                .lineLimit(1)
                .fixedSize()
                .accessibilityIdentifier(marker.identifier)
        }
    }

    private var foregroundPresentation: MailboxRowForegroundPresentation {
        MailboxRowForegroundPresentation.resolve(selected: selected)
    }

    /// The subject's colour: on the Mac, full primary while unread and dimmed once read, so
    /// unread rows stand out by colour as well as weight (`MailboxRowStyle`).
    private var titleColor: Color {
        #if os(macOS)
        MailboxRowStyle.subjectColor(unread: row.isUnread)
        #else
        foregroundPresentation.primary.color
        #endif
    }

    /// The sender's colour: on the Mac a step dimmer than the subject once read.
    private var senderColor: Color {
        #if os(macOS)
        MailboxRowStyle.senderColor(unread: row.isUnread)
        #else
        foregroundPresentation.primary.color
        #endif
    }

    private var previewColor: Color {
        #if os(macOS)
        MailboxRowStyle.previewColor(unread: row.isUnread)
        #else
        foregroundPresentation.secondary.color
        #endif
    }

    /// The read dot's gutter; no avatar. On the Mac the dot is a plain accent dot in a fixed
    /// gutter before the sender; elsewhere it is the read-state toggle's placeholder, centred on
    /// the sender's line.
    @ViewBuilder
    private var leadingIdentity: some View {
        #if os(macOS)
        if showsReadState {
            MailboxUnreadDot(isUnread: row.isUnread)
                // On the narrow row's first line, centred on the sender.
                .frame(height: widthClass == .narrow ? Self.narrowFirstLineHeight : nil)
                .padding(.trailing, MailboxListMetrics.unreadGutterSpacing)
        }
        #else
        if showsReadState {
            unreadIndicatorPlaceholder
                .alignmentGuide(.mailRowSenderLine) { $0[VerticalAlignment.center] }
        }
        #endif
    }

    /// The Mac narrow row's first line (13 pt), where its read dot centres.
    static let narrowFirstLineHeight: CGFloat = 16

    var body: some View {
        switch widthClass {
        case .wide:
            #if os(macOS)
            // The dot's gutter, the fixed 150 pt sender column, 16 pt, then the subject: every
            // row's subject starts on one x (`MacMailRowNativePainter` draws the same).
            HStack(spacing: 0) {
                leadingIdentity
                MailRowSenderLabel(name: senderIdentity.displayName, count: threadCount, isUnread: row.isUnread)
                    .frame(width: metrics.senderColumnWidth, alignment: .leading)
                    .padding(.trailing, MailboxListMetrics.senderSubjectGap)
                subjectAndPreview
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .layoutPriority(MailboxRowLayoutPriority.subjectAndPreview)
                // The chips right-aligned before the star's lane, only on rows that have them:
                // a chip-less row's preview runs on to the lanes.
                let chipSlot = MailRowChipSlot(
                    chips: MailRowLabelChips(row.labelTitles),
                    reminderLabel: MailboxRowReminderPlacement.inChipSlot(widthClass) ? reminderLabel : nil
                )
                if !chipSlot.isEmpty {
                    chipSlot
                        .padding(.leading, MailboxListMetrics.chipSlotGap)
                        .layoutPriority(MailboxRowLayoutPriority.trailingMetadata)
                }
            }
            #else
            HStack(spacing: MailboxListMetrics.contentSpacing) {
                leadingIdentity
                Text(senderIdentity.displayName)
                .font(PlainpostTokens.Typography.body.weight(row.isUnread ? .semibold : .regular))
                .foregroundStyle(titleColor)
                .lineLimit(1)
                .frame(
                    minWidth: metrics.senderMinimumWidth,
                    idealWidth: metrics.senderColumnWidth,
                    maxWidth: metrics.senderColumnWidth,
                    alignment: .leading
                )
                .layoutPriority(MailboxRowLayoutPriority.sender)
                subjectAndPreview
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .layoutPriority(MailboxRowLayoutPriority.subjectAndPreview)
                labelChips
            }
            #endif
        case .narrow:
            HStack(alignment: Self.narrowAlignment, spacing: Self.narrowLeadingSpacing) {
                leadingIdentity
                VStack(alignment: .leading, spacing: MailboxListMetrics.narrowLineSpacing) {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        #if os(macOS)
                        MailRowSenderLabel(name: senderIdentity.displayName, count: threadCount, isUnread: row.isUnread)
                            .fixedSize(horizontal: false, vertical: true)
                            .layoutPriority(1)
                        #else
                        Text(senderIdentity.displayName)
                            .font(narrowPrimaryFont)
                            .foregroundStyle(senderColor)
                            .lineLimit(1)
                            .layoutPriority(1)
                        #endif
                        SmartInboxSignalIcons(signals: signals, selected: selected)
                        Spacer(minLength: 6)
                    }
                    .alignmentGuide(.mailRowSenderLine) { $0[VerticalAlignment.center] }
                    #if os(iOS)
                    // The phone's row grows to fit, so it keeps subject and preview on lines of their own.
                    Text(row.subject)
                        .font(narrowPrimaryFont)
                        .foregroundStyle(foregroundPresentation.primary.color)
                        .lineLimit(1)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    Text(row.preview)
                        .font(narrowSecondaryFont)
                        .foregroundStyle(foregroundPresentation.secondary.color)
                        .lineLimit(2)
                    #else
                    HStack(spacing: PlainpostTokens.Spacing.xs) {
                        draftMarker
                        narrowSubjectAndPreview
                            .lineLimit(1)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        labelChips
                    }
                    #endif
                }
            }
        }
    }

    /// The narrow row's space after its leading gutter: the Mac's dot gutter carries its own.
    /// The Mac's dot sits in its first line's frame at the top; elsewhere the dot centres on the
    /// sender's line, however many lines follow.
    #if os(macOS)
    private static let narrowLeadingSpacing: CGFloat = 0
    private static let narrowAlignment: VerticalAlignment = .top
    #else
    private static let narrowLeadingSpacing: CGFloat = MailboxListMetrics.contentSpacing
    private static let narrowAlignment: VerticalAlignment = .mailRowSenderLine
    #endif

    /// The thread's labels before the date, as the iPhone's row shows them: two chips and "+N",
    /// each cut short past `MailRowLabelChips.titleLimit`. `MacMailRowNativePainter` draws the same.
    @ViewBuilder
    private var labelChips: some View {
        if !row.labelTitles.isEmpty {
            MailRowLabelChipsView(chips: MailRowLabelChips(row.labelTitles), truncatesTitles: true)
                .fixedSize()
                .layoutPriority(MailboxRowLayoutPriority.trailingMetadata)
        }
    }

    /// Subject then preview as one text, so the preview takes what the subject leaves.
    private var narrowSubjectAndPreview: Text {
        Text(Self.oneLine(row.subject, limit: 200))
            .font(PlainpostTokens.Typography.body.weight(MailboxRowStyle.subjectWeight(unread: row.isUnread)))
            .foregroundStyle(titleColor)
            + Text("  ")
            + Text(Self.oneLine(row.preview, limit: 300))
            .font(narrowSecondaryFont)
            .foregroundStyle(previewColor)
    }

    private var narrowPrimaryFont: Font {
        #if os(iOS)
        return .subheadline.weight(row.isUnread ? .semibold : .medium)
        #else
        return PlainpostTokens.Typography.body.weight(row.isUnread ? .semibold : .medium)
        #endif
    }

    private var narrowSecondaryFont: Font {
        #if os(iOS)
        return .footnote
        #else
        return PlainpostTokens.Typography.footnote
        #endif
    }

    private var subjectAndPreview: some View {
        MailRowSubjectPreviewLayout(spacing: MailboxListMetrics.subjectPreviewSpacing) {
            draftMarker
            Text(Self.oneLine(row.subject, limit: 200))
                .fontWeight(row.isUnread ? Self.unreadSubjectWeight : Self.readSubjectWeight)
                .foregroundStyle(titleColor)
                .lineLimit(1)
            Text(Self.oneLine(row.preview, limit: 300))
                .foregroundStyle(previewColor)
                .lineLimit(1)
                // Clipped: a preview with no room left draws nothing, not its first letter.
                .frame(minWidth: 0, maxWidth: .infinity, alignment: .leading)
                .clipShape(MailRowHorizontalClip())
        }
    }

    /// As much of `text` as one line of the widest list can show, on one line, its cut-short
    /// ending one "…" (`MailPreviewText.oneLine`). A row measures its texts several times as it
    /// lays out, each time the whole string: a long preview cost milliseconds a row.
    static func oneLine(_ text: String, limit: Int) -> String {
        MailPreviewText.oneLine(text, limit: limit)
    }

    /// The subject's weight on the Mac follows `MailboxRowStyle.subjectWeight` (medium unread,
    /// regular read: the sender alone is semibold); the iPad keeps semibold and medium.
    #if os(macOS)
    static let readSubjectWeight: Font.Weight = MailboxRowStyle.subjectWeight(unread: false)
    static let unreadSubjectWeight: Font.Weight = MailboxRowStyle.subjectWeight(unread: true)
    #else
    static let readSubjectWeight: Font.Weight = .medium
    static let unreadSubjectWeight: Font.Weight = .semibold
    #endif

    private var unreadIndicatorPlaceholder: some View {
        Color.clear
            .frame(
                width: MailboxListMetrics.unreadDotWidth,
                height: MailboxListMetrics.unreadDotWidth
            )
            .anchorPreference(key: MailboxReadStateIndicatorAnchorKey.self, value: .bounds) { $0 }
            .accessibilityHidden(true)
    }
}

/// The Mac row's read dot: a 6 pt accent dot in the row's fixed leading gutter while the
/// message is unread, the gutter empty once read. The row's spoken value says unread.
struct MailboxUnreadDot: View {
    let isUnread: Bool

    var body: some View {
        Circle()
            .fill(PlainpostTokens.Palette.accent)
            .frame(width: MailboxListMetrics.unreadDotDiameter, height: MailboxListMetrics.unreadDotDiameter)
            .opacity(isUnread ? 1 : 0)
            .frame(width: MailboxListMetrics.unreadGutterWidth)
            .accessibilityHidden(true)
    }
}

/// A date group's header in the Mac list ("Today", "October"): a quiet 12 pt medium label at the
/// foot of its row, where the rows' avatars start, with no rule. The list paints it natively
/// (`MacMailRowNativePainter.paintHeader`) as this lays it out.
struct MailListDateHeader: View {
    let title: String

    var body: some View {
        Text(title)
            .font(PlainpostTokens.Typography.footnote.weight(.medium))
            .foregroundStyle(MailListDateHeaderMetrics.color)
            .lineLimit(1)
            .frame(height: MailListDateHeaderMetrics.lineHeight)
            .padding(.leading, MailListDateHeaderMetrics.leadingInset)
            .padding(.trailing, MailboxListMetrics.horizontalPadding)
            .padding(.bottom, MailListDateHeaderMetrics.spaceBelow)
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottomLeading)
            .accessibilityAddTraits(.isHeader)
    }
}

/// A row's subject then its preview, by the rules `MacMailRowNativePainter` draws them with: any
/// leading marks at their own size, then the subject at its full width or cut short at the
/// line's end, then the preview in what's left after 11 pt, or none when 4 pt or less is left.
/// (An `HStack` kept the preview's first letter in view by cutting the subject shorter, at
/// some widths only, so a row shifted as the pointer reached it.)
struct MailRowSubjectPreviewLayout: Layout {
    let spacing: CGFloat

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let height = subviews.map { $0.sizeThatFits(.unspecified).height }.max() ?? 0
        if let width = proposal.width { return CGSize(width: width, height: height) }
        let ideal = subviews.map { $0.sizeThatFits(.unspecified).width }
        return CGSize(width: ideal.reduce(0, +) + spacing * CGFloat(max(subviews.count - 1, 0)), height: height)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        guard subviews.count >= 2 else {
            subviews.first?.place(at: CGPoint(x: bounds.minX, y: bounds.midY), anchor: .leading,
                                  proposal: ProposedViewSize(width: bounds.width, height: bounds.height))
            return
        }
        var x = bounds.minX
        for mark in subviews.dropLast(2) {
            let size = mark.sizeThatFits(.unspecified)
            mark.place(at: CGPoint(x: x, y: bounds.midY), anchor: .leading, proposal: ProposedViewSize(size))
            x += size.width + spacing
        }
        let subject = subviews[subviews.count - 2], preview = subviews[subviews.count - 1]
        let subjectWidth = max(0, min(subject.sizeThatFits(.unspecified).width, bounds.maxX - x))
        subject.place(at: CGPoint(x: x, y: bounds.midY), anchor: .leading,
                      proposal: ProposedViewSize(width: subjectWidth, height: bounds.height))
        let previewLeft = x + subjectWidth + spacing
        let previewWidth = bounds.maxX - previewLeft > 4 ? bounds.maxX - previewLeft : 0
        preview.place(at: CGPoint(x: min(previewLeft, bounds.maxX), y: bounds.midY), anchor: .leading,
                      proposal: ProposedViewSize(width: previewWidth, height: bounds.height))
    }
}

/// Clips left and right only: a tall glyph (an emoji) keeps its top and bottom.
struct MailRowHorizontalClip: Shape {
    func path(in rect: CGRect) -> Path {
        Path(rect.insetBy(dx: 0, dy: -rect.height))
    }
}

/// A row's sender, then the thread's message count right after the name ("Priya Shah 2"),
/// quiet and small, as Superhuman sets it: the count belongs to the conversation, not to a
/// far column of its own. The name truncates to leave the count room (`MailRowSenderCountLayout`);
/// `MacMailRowNativePainter` draws the same. The inbox, search and the special lists use it.
struct MailRowSenderLabel: View {
    let name: String
    let count: Int?
    let isUnread: Bool

    var body: some View {
        MailRowSenderCountLayout(gap: MailboxRowStyle.countGap) {
            Text(name)
                .font(PlainpostTokens.Typography.body.weight(MailboxRowStyle.senderWeight(unread: isUnread)))
                .foregroundStyle(MailboxRowStyle.senderColor(unread: isUnread))
                .lineLimit(1)
            if let count {
                Text("\(count)")
                    .font(PlainpostTokens.Typography.footnote.monospacedDigit())
                    .foregroundStyle(MailboxRowStyle.countColor)
                    .lineLimit(1)
                    .fixedSize()
                    .accessibilityLabel("\(count) messages")
            }
        }
    }
}

/// The sender at its own width, cut short where the count after it wouldn't fit, then the
/// count `gap` after it, both centred on the row.
struct MailRowSenderCountLayout: Layout {
    let gap: CGFloat

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let sizes = subviews.map { $0.sizeThatFits(.unspecified) }
        let height = sizes.map(\.height).max() ?? 0
        let ideal = sizes.map(\.width).reduce(0, +) + gap * CGFloat(max(subviews.count - 1, 0))
        return CGSize(width: proposal.width.map { min($0, ideal) } ?? ideal, height: height)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        guard let sender = subviews.first else { return }
        let count = subviews.count > 1 ? subviews[1] : nil
        let countWidth = count.map { $0.sizeThatFits(.unspecified).width + gap } ?? 0
        let senderWidth = max(0, min(sender.sizeThatFits(.unspecified).width, bounds.width - countWidth))
        sender.place(at: CGPoint(x: bounds.minX, y: bounds.midY), anchor: .leading,
                     proposal: ProposedViewSize(width: senderWidth, height: bounds.height))
        count?.place(at: CGPoint(x: bounds.minX + senderWidth + gap, y: bounds.midY), anchor: .leading,
                     proposal: .unspecified)
    }
}

/// Where a returned reminder's mark sits. On the Mac's wide row it ends the label chips' slot,
/// so the star and time stay in their fixed lanes and the chips and the mark end on one x row
/// to row (r8 panel: in the state slot it pushed the slot left and ended 8 pt past the chips).
/// Elsewhere it stays in the state slot.
enum MailboxRowReminderPlacement {
    static func inChipSlot(_ widthClass: MailboxListWidthClass) -> Bool {
        #if os(macOS)
        widthClass == .wide
        #else
        false
        #endif
    }
}

/// The row's resting state at its trailing edge: the reminder's mark and the pin when it has
/// them, then the star's lane and the time's, both fixed. The hover actions take this slot's
/// place (`MailboxRowTrailingSlotPresentation`).
struct MailboxRowStateLanes: View {
    var reminderLabel: String?
    var isPinned = false
    let isFlagged: Bool
    let dateLabel: String

    var body: some View {
        HStack(spacing: MailboxRowStyle.clusterSpacing) {
            if let reminderLabel {
                ReminderRowMark(label: reminderLabel)
            }
            if isPinned {
                Image(systemName: "pin.fill")
                    .accessibilityLabel("Pinned")
            }
            Group {
                if isFlagged {
                    Image(systemName: "star.fill")
                        .font(PlainpostTokens.Typography.glyph(MailboxRowStyle.starSize))
                        .foregroundStyle(MailboxRowStyle.starColor)
                        .accessibilityLabel("Starred")
                } else {
                    Color.clear.frame(width: 1, height: 1).accessibilityHidden(true)
                }
            }
            .frame(width: MailboxRowStyle.starLaneWidth, alignment: .trailing)
            Text(dateLabel)
                .font(PlainpostTokens.Typography.footnote.monospacedDigit())
                .fixedSize()
                .frame(minWidth: MailboxRowStyle.dateLaneWidth, alignment: .trailing)
        }
    }
}

struct MailMessageListRow: View {
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides
    @Environment(\.plainpostNow) private var plainpostNow
    @Environment(\.mailRowMenuActions) private var rowMenuActions
    @Environment(\.mailSnoozeActions) private var snoozeActions
    let row: MessageRowModel
    let selected: Bool
    let widthClass: MailboxListWidthClass
    @ObservedObject var mailActions: InboxMailActionViewModel
    @ObservedObject var labelActions: MessageLabelActions
    @ObservedObject var quickActionFocus: MailboxRowQuickActionFocusCoordinator
    let openMessage: (String) -> Void
    let openLabelCommandCenter: (MessageRowModel) -> Void
    let performMessageAction: (InboxMailAction, String) -> Void
    /// A checkbox before the row, for a list whose messages are ticked (Ask Mail's, or the Mac
    /// list's bulk selection); nil for none.
    var check: MailRowCheck? = nil
    /// The row is in the Mac list's bulk selection: it gets the selected fill (the leading
    /// bar stays on the focused row).
    var inSelection = false
    /// ⌘-click and ⇧-click (`extending`) select instead of opening; nil where they open.
    var selectRow: ((_ messageID: String, _ extending: Bool) -> Void)? = nil
    /// Whether the row offers its own actions (hover buttons, context menu, read toggle). Off
    /// in Ask Mail's list, where changes go through the chat.
    var allowsActions = true
    /// Whether the row shows if its message is read (the dot and its toggle).
    var showsReadState = MailboxListMetrics.showsReadDot
    private let senderIdentity: MailSenderIdentity
    let persistentAccessibilityPresentation: MessageRowPersistentAccessibilityPresentation
    @Environment(\.mailReplyDraftKeys) private var replyDraftKeys
    @Environment(\.mailAutoDraftKeys) private var autoDraftKeys
    @State private var isHovering = false
    @State private var hasQuickActionFocus = false

    static let actionSurface = MessageRowActionSurface.standard
    static let accessibilityHierarchy = MailboxRowAccessibilityHierarchy.containActionControls

    init(
        row: MessageRowModel,
        selected: Bool,
        widthClass: MailboxListWidthClass = .narrow,
        mailActions: InboxMailActionViewModel,
        labelActions: MessageLabelActions = .preview(),
        quickActionFocus: MailboxRowQuickActionFocusCoordinator = .init(),
        openMessage: @escaping (String) -> Void = { _ in },
        openLabelCommandCenter: @escaping (MessageRowModel) -> Void = { _ in },
        performMessageAction: @escaping (InboxMailAction, String) -> Void,
        check: MailRowCheck? = nil,
        inSelection: Bool = false,
        selectRow: ((String, Bool) -> Void)? = nil,
        allowsActions: Bool = true,
        showsReadState: Bool = MailboxListMetrics.showsReadDot
    ) {
        self.showsReadState = showsReadState
        self.check = check
        self.inSelection = inSelection
        self.selectRow = selectRow
        self.allowsActions = allowsActions
        self.row = row
        self.selected = selected
        self.widthClass = widthClass
        self.mailActions = mailActions
        self.labelActions = labelActions
        self.quickActionFocus = quickActionFocus
        self.openMessage = openMessage
        self.openLabelCommandCenter = openLabelCommandCenter
        self.performMessageAction = performMessageAction
        let senderIdentity = MailSenderIdentity(
            sender: row.sender,
            displayName: row.senderDisplayName
        )
        self.senderIdentity = senderIdentity
        self.persistentAccessibilityPresentation = .resolve(
            row: row,
            senderIdentity: senderIdentity,
            selected: selected
        )
    }

    var controlPresentation: MailboxRowControlPresentation {
        .siblingActivationReadStateAndQuickActions
    }

    var readStateTogglePresentation: MailboxReadStateTogglePresentation {
        .resolve(isUnread: row.isUnread)
    }

    var readStateToggleIsDisabled: Bool {
        mailActions.isPending(messageID: row.id)
    }

    private var forcesReadStateToggleHover: Bool {
        previewOverrides.hoveredReadStateMessageID == row.id
    }

    var metadataSignals: SmartInboxSignalSet {
        SmartInboxSignalSet(priority: row.smartPriority, requiresAction: row.requiresAction)
    }

    var labelMenuControls: [MessageLabelMenuControl] {
        switch labelActions.menuContent(for: row.id) {
        case .loading:
            [.loading]
        case .loadFailed:
            [.retry]
        case .empty:
            [.empty]
        case .items(let items):
            items.map(MessageLabelMenuControl.item)
        }
    }

    var trailingMetadataPresentation: MailboxRowTrailingMetadataPresentation {
        MailboxRowTrailingMetadataPresentation(
            signals: metadataSignals,
            isPinned: row.isPinned,
            isFlagged: row.isFlagged,
            isReturnedReminder: row.isReturnedReminder,
            reminderLabel: MailRowReminder.label(returnedAt: row.returnedReminderAt, now: plainpostNow()),
            threadMessageCount: row.threadMessageCount > 1 ? row.threadMessageCount : nil,
            dateLabel: row.dateLabel,
            showsQuickActions: showsQuickActions
        )
    }

    static func quickActionAccessibilityLabels(hasEffectiveLabels: Bool) -> [String] {
        MailboxRowQuickAction.allCases.map {
            $0.accessibilityLabel(hasEffectiveLabels: hasEffectiveLabels)
        }
    }

    private var metrics: MailboxListMetrics {
        MailboxListMetrics.resolve(widthClass)
    }

    private var foregroundPresentation: MailboxRowForegroundPresentation {
        MailboxRowForegroundPresentation.resolve(selected: selected)
    }

    private var showsQuickActions: Bool {
        guard !previewOverrides.suppressesRowHover else { return false }
        return Self.resolveShowsQuickActions(
            hovered: isRowHoveredForPresentation,
            hasQuickActionFocus: hasQuickActionFocus,
            allowsActions: allowsActions
        )
            || (allowsActions && quickActionFocus.requestedLabelMessageID == row.id)
    }

    private var isRowHoveredForPresentation: Bool {
        if let hoveredMailboxRowID = previewOverrides.hoveredMailboxRowID {
            return hoveredMailboxRowID == row.id
        }
        return isHovering
    }

    /// The actions show under the pointer, or while the keyboard is in them (the label
    /// center's close hands focus back to them). The selected row shows its resting state: E,
    /// H and S act on it from the keyboard.
    static func resolveShowsQuickActions(
        hovered: Bool,
        hasQuickActionFocus: Bool,
        allowsActions: Bool = true
    ) -> Bool {
        allowsActions && (hovered || hasQuickActionFocus)
    }

    var body: some View {
        HStack(spacing: MailboxListMetrics.quickActionSpacing) {
            if let check {
                Toggle(isOn: Binding(get: { check.isOn }, set: { _ in check.toggle() })) { EmptyView() }
                    #if os(macOS)
                    .toggleStyle(.checkbox)
                    #endif
                    .labelsHidden()
                    .accessibilityLabel(Text("\(check.title) \(senderIdentity.displayName), \(row.subject)"))
                    .accessibilityIdentifier("mail.row.check.\(row.id)")
            }
            Button(action: activate) {
                rowContent
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityLabel(persistentAccessibilityPresentation.label)
            .accessibilityValue(
                MailRowContent.conversation(row, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys)
                    .accessibilityValue(selected: selected)
            )
            .accessibilityAddTraits(selected ? .isSelected : [])
            .accessibilityHint(Text(controlPresentation.accessibilityHint))
            .overlayPreferenceValue(MailboxReadStateIndicatorAnchorKey.self) { anchor in
                // Centre the toggle on the placeholder's laid-out frame so it
                // tracks the sender's line however the row's text sizes itself.
                GeometryReader { proxy in
                    if let anchor {
                        let indicator = proxy[anchor]
                        MailboxReadStateToggle(
                            presentation: readStateTogglePresentation,
                            unreadColor: foregroundPresentation.unread.color,
                            isRowHovered: isRowHoveredForPresentation,
                            forceDirectHover: forcesReadStateToggleHover,
                            isDisabled: readStateToggleIsDisabled || !allowsActions,
                            action: toggleReadState
                        )
                        .position(x: indicator.midX, y: indicator.midY)
                    }
                }
            }

            trailingSlot
        }
        .padding(.leading, MailboxListMetrics.leadingPadding)
        .padding(.trailing, MailboxListMetrics.horizontalPadding)
        #if os(iOS)
        .background(
            selected ? PlainpostTokens.Palette.selectionFill : Color.clear,
            in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control)
        )
        #else
        .background {
            if let anchors = snoozeActions?.anchors {
                RemindMeAnchorMarker(anchor: .rowFrame(row.id), anchors: anchors)
            }
        }
        // The neutral fill and accent bar replace the native highlight, which the list hides;
        // the row under the pointer gets a quieter fill of the same grey (`listRowChrome`).
        .listRowChrome(
            selected: selected, inSelection: inSelection, hovered: $isHovering,
            hoverOverride: previewOverrides.hoveredMailboxRowID.map { $0 == row.id },
            suppressesHover: !allowsActions || previewOverrides.suppressesRowHover
        )
        #endif
        #if os(iOS)
        .overlay(alignment: .bottom) {
            Rectangle()
                .fill(PlainpostTokens.Palette.hairline.opacity(0.42))
                .frame(height: 1)
        }
        #endif
        // The Mac list has no row rules: rows are told apart by their air, as in Superhuman.
        .contentShape(Rectangle())
        #if os(iOS)
        // The pointer's hover (an iPad's) shows the row's actions; the Mac's comes from `listRowChrome`.
        .onHover { isHovering = $0 }
        #endif
        .contextMenu {
            if allowsActions {
                if let unmute = rowMenuActions?.unmute(row.id) {
                    Button("Unmute", systemImage: "bell") { unmute() }
                        .accessibilityIdentifier("mailbox.row.unmute")
                    Divider()
                }
                ForEach(Self.actionSurface.contextMenuActions) { action in
                    contextMenuControl(action)
                }
                .disabled(mailActions.isPending(messageID: row.id))
            }
        }
        #if os(iOS)
        .swipeActions(edge: .leading, allowsFullSwipe: true) {
            Button(
                row.isUnread ? "Mark as Read" : "Mark as Unread",
                systemImage: row.isUnread ? "envelope.open" : "envelope.badge"
            ) {
                perform(row.isUnread ? .markRead : .markUnread)
            }
            .tint(.blue)
            .disabled(mailActions.isPending(messageID: row.id))
        }
        .swipeActions(edge: .trailing, allowsFullSwipe: true) {
            Button("Delete", systemImage: "trash", role: .destructive) {
                perform(.delete)
            }
            .disabled(mailActions.isPending(messageID: row.id))
        }
        #endif
        .accessibilityElement(children: Self.accessibilityHierarchy.childBehavior)
    }

    @ViewBuilder
    private var rowContent: some View {
        let lines = MailboxRowLines(
            row: row, senderIdentity: senderIdentity, widthClass: widthClass,
            signals: trailingMetadataPresentation.signals, selected: selected, showsReadState: showsReadState,
            reminderLabel: trailingMetadataPresentation.reminderLabel
        )
        #if os(iOS)
        if widthClass == .narrow {
            lines.frame(minHeight: metrics.fixedRowHeight)
        } else {
            lines.frame(height: metrics.fixedRowHeight)
        }
        #else
        lines.frame(height: metrics.fixedRowHeight)
        #endif
    }

    /// The resting lanes against the row's trailing edge, 8 pt apart: the signals, then the
    /// state slot (reminder, pin, star, time), which the hover actions replace in place. The
    /// thread's count sits beside the sender (`MailRowSenderLabel`).
    private func trailingMetadata(showsSignals: Bool, showsActions: Bool) -> some View {
        let presentation = trailingMetadataPresentation
        return HStack(spacing: MailboxRowStyle.clusterSpacing) {
            // None at all without signals: an empty one still took the cluster's 8 pt spacing.
            if showsSignals, !presentation.signals.items.isEmpty {
                SmartInboxSignalIcons(signals: presentation.signals, selected: selected)
            }
            MailboxRowStateLanes(
                reminderLabel: MailboxRowReminderPlacement.inChipSlot(widthClass) ? nil : presentation.reminderLabel,
                isPinned: presentation.isPinned,
                isFlagged: presentation.isFlagged, dateLabel: presentation.dateLabel
            )
            // Hidden, not gone, under the actions: the slot keeps its width, so nothing moves.
            .opacity(showsActions ? 0 : 1)
            .accessibilityHidden(showsActions)
            .frame(minWidth: MailboxListMetrics.trailingActionSlotWidth, alignment: .trailing)
            // The time opens the row, as the rest of it does.
            .contentShape(Rectangle())
            .onTapGesture(perform: activate)
            .overlay(alignment: .trailing) {
                if showsActions { hoverActionBar }
            }
        }
        .font(.caption)
        .foregroundStyle(foregroundPresentation.secondary.color)
        .lineLimit(1)
        .fixedSize()
        .layoutPriority(MailboxRowLayoutPriority.trailingMetadata)
    }

    private var hoverActionBar: some View {
        MailboxRowHoverActionBar(
            actions: MailboxRowHoverActions.all,
            isStarred: row.isFlagged,
            rowID: row.id,
            actionsDisabled: mailActions.isPending(messageID: row.id),
            focusRequest: quickActionFocus.requestedLabelMessageID == row.id,
            consumeFocusRequest: {
                _ = quickActionFocus.consumeLabelFocusRequest(for: row.id)
            },
            onFocusChange: { hasQuickActionFocus = $0 },
            perform: performHoverAction
        )
    }

    private var trailingSlot: some View {
        #if os(iOS)
        // Touch exposes row actions through the context menu. Keeping the
        // desktop hover capsule's width here truncates every iPhone subject.
        return VStack(alignment: .trailing, spacing: 2) {
            Text(trailingMetadataPresentation.dateLabel)
                .lineLimit(1)
                .minimumScaleFactor(0.8)
            HStack(spacing: PlainpostTokens.Spacing.xs) {
                if trailingMetadataPresentation.isPinned {
                    Image(systemName: "pin.fill")
                }
                if let count = trailingMetadataPresentation.threadMessageCount {
                    Text("\(count)")
                }
            }
        }
        .font(.caption)
        .foregroundStyle(foregroundPresentation.secondary.color)
        .frame(width: 68, alignment: .trailing)
        #else
        let presentation = MailboxRowTrailingSlotPresentation.resolve(
            showsQuickActions: showsQuickActions
        )
        // The row's text runs to 16 pt before the lanes (4 pt of the row's spacing, 12 here). No
        // fade: the painted row the pointer reaches shows the actions at once, and this row must
        // match it.
        // The wide row's chip slot ends 8 pt before the lanes (`MailRowChipSlot`).
        let gap = widthClass == .wide ? MailboxListMetrics.chipSlotGap : MailboxListMetrics.trailingTextGap
        return trailingMetadata(showsSignals: widthClass == .wide, showsActions: !presentation.showsStateLanes)
            .padding(.leading, gap - MailboxListMetrics.quickActionSpacing)
            .layoutPriority(MailboxRowLayoutPriority.trailingMetadata)
        #endif
    }

    @ViewBuilder
    private func contextMenuControl(_ action: MessageRowContextMenuAction) -> some View {
        switch action {
        case .archive:
            Button(action.title ?? "", systemImage: action.systemImage ?? "") {
                perform(.archive)
            }
        case .notDone:
            if let markNotDone = rowMenuActions?.notDone(row.id) {
                Button(action.title ?? "", systemImage: action.systemImage ?? "") {
                    markNotDone()
                }
                .accessibilityIdentifier("mailbox.row.notDone")
            }
        case .readState:
            Button(
                row.isUnread ? "Mark as Read" : "Mark as Unread",
                systemImage: row.isUnread ? "envelope.open" : "envelope.badge"
            ) {
                perform(row.isUnread ? .markRead : .markUnread)
            }
        case .flag:
            Button(row.isFlagged ? "Unstar" : "Star", systemImage: row.isFlagged ? "star.slash" : "star") {
                perform(row.isFlagged ? .unflag : .flag)
            }
        case .snooze:
            if let snoozeActions, let entry = snoozeActions.entry(for: row) {
                Button { snoozeActions.request(row) } label: {
                    MessageMenuEntryLabel(entry: entry)
                }
                .disabled(!entry.isEnabled)
                .accessibilityIdentifier("mailbox.row.snooze")
            }
        case .move:
            let folders = rowMenuActions?.moveDestinations(row.id) ?? []
            Menu("Move to", systemImage: "folder") {
                ForEach(folders, id: \.path) { folder in
                    Button(folder.name, systemImage: MailboxFolder.systemImage(for: folder.role)) {
                        perform(.move(to: folder.path))
                    }
                }
            }
            .disabled(folders.isEmpty)
        case .labels:
            Menu("Labels", systemImage: "tag") {
                MessageLabelMenuContents(
                    messageID: row.id,
                    labelActions: labelActions
                )
            }
        case .spam:
            if let spam = rowMenuActions?.spamAction(row.id) {
                Button(spam.entry.title, systemImage: spam.entry.systemImage) {
                    if let action = spam.mailAction { perform(action) }
                }
                .disabled(spam.mailAction == nil)
                .accessibilityIdentifier("mailbox.row.spam")
            }
        case .separator:
            Divider()
        case .delete:
            Button("Delete", systemImage: "trash", role: .destructive) {
                perform(.delete)
            }
        }
    }

    func perform(_ action: InboxMailAction) {
        performMessageAction(action, row.id)
    }

    func toggleReadState() {
        perform(readStateTogglePresentation.action)
    }

    func activate() {
        #if os(macOS)
        let flags = NSApp.currentEvent?.modifierFlags ?? []
        switch MailRowClick.resolve(command: flags.contains(.command), shift: flags.contains(.shift), selects: selectRow != nil) {
        case .toggle: selectRow?(row.id, false)
        case .extend: selectRow?(row.id, true)
        case .open: openMessage(row.id)
        }
        #else
        openMessage(row.id)
        #endif
    }

    func openLabels() {
        openLabelCommandCenter(row)
    }

    private func performHoverAction(_ action: MailboxRowHoverAction) {
        switch action {
        case .done:
            if let mailAction = MailboxRowHoverActions.mailAction(for: action, isStarred: row.isFlagged) {
                perform(mailAction)
            }
        case .snooze:
            if let snoozeActions, snoozeActions.entry(for: row)?.isEnabled == true {
                snoozeActions.request(row)
            }
        case .star:
            if let mailAction = MailboxRowHoverActions.mailAction(for: action, isStarred: row.isFlagged) {
                perform(mailAction)
            }
        }
    }
}

/// Label data is deliberately loaded when its menu is presented, not while a
/// mailbox row is recycled during scrolling. This keeps label I/O and its
/// observable updates off the hot scroll path.
private struct MessageLabelMenuContents: View {
    let messageID: String
    @ObservedObject var labelActions: MessageLabelActions

    private var controls: [MessageLabelMenuControl] {
        switch labelActions.menuContent(for: messageID) {
        case .loading:
            [.loading]
        case .loadFailed:
            [.retry]
        case .empty:
            [.empty]
        case .items(let items):
            items.map(MessageLabelMenuControl.item)
        }
    }

    var body: some View {
        Group {
            ForEach(controls) { control in
                controlView(control)
            }
        }
        .task(id: MessageLabelRowRefreshKey(
            messageID: messageID,
            revision: labelActions.revision
        )) {
            await labelActions.runAppearanceTask(messageID: messageID)
        }
    }

    @ViewBuilder
    private func controlView(_ control: MessageLabelMenuControl) -> some View {
        switch control {
        case .loading, .empty:
            Text(control.title)
        case .retry:
            Button(control.title, systemImage: control.systemImage ?? "arrow.clockwise") {
                Task { await labelActions.retry(messageID: messageID) }
            }
        case .item(let item):
            labelButton(item)
        }
    }

    @ViewBuilder
    private func labelButton(_ item: MessageLabelMenuItem) -> some View {
        let button = Button {
            let labels = labelActions
            let messageID = messageID
            Task {
                // "Labeled Work · Undo", as the label palette leaves it, once the change took.
                if let change = await labels.toggle(
                    labelID: item.id, title: item.title, on: !item.hasUserOrSmartInboxOwnership, messageIDs: [messageID]
                ) {
                    MailLabelUndo.offer(change, labels: labels)
                }
            }
        } label: {
            Label(item.title, systemImage: item.isEffective ? "checkmark" : "tag")
        }
        if let help = item.ownershipHelp {
            button.help(help)
        } else {
            button
        }
    }
}

struct MessageLabelRowRefreshKey: Equatable, Hashable, Sendable {
    let messageID: String
    let revision: UInt64
}

struct ApprovalQueueListColumn: View {
    @ObservedObject var viewModel: ApprovalQueueViewModel
    var heldChanges: HeldChangesModel?
    @Binding var selectedFilter: ApprovalQueueFilter
    @Binding var selectedRequestID: String?

    private var items: [ApprovalQueueItemModel] {
        viewModel.items(matching: selectedFilter)
    }

    var body: some View {
        ApprovalsListBody(approvalQueue: viewModel, heldChanges: heldChanges, filter: $selectedFilter, selection: $selectedRequestID)
        .navigationTitle(ApprovalsCopy.title)
        #if os(macOS)
        .navigationSubtitle("\(items.count) \(items.count == 1 ? "request" : "requests")")
        #endif
        .navigationSplitViewColumnWidth(min: 300, ideal: 380, max: 500)
        .task {
            try? await viewModel.refresh()
            await heldChanges?.refresh()
            resolveSelection()
        }
        .onChange(of: selectedFilter) { _, _ in
            resolveSelection()
        }
        .onChange(of: viewModel.items) { _, _ in
            resolveSelection()
        }
    }

    private func resolveSelection() {
        if !items.contains(where: { $0.id == selectedRequestID }) {
            selectedRequestID = items.first?.id
        }
    }
}

/// A Mac sidebar row: a destination, or one account's folder.
enum PlainpostSidebarItem: Hashable {
    case destination(PlainpostDestination)
    case folder(MailFolderRef)
    case starred

    /// The row the sidebar shows as selected: an open folder or Starred, else the destination.
    static func current(destination: PlainpostDestination, folder: MailFolderRef?, starred: Bool = false) -> PlainpostSidebarItem {
        if starred { return .starred }
        return folder.map(PlainpostSidebarItem.folder) ?? .destination(destination)
    }

    func apply(
        selectDestination: (PlainpostDestination) -> Void, openFolder: (MailFolderRef) -> Void,
        openStarred: () -> Void = {}
    ) {
        switch self {
        case .destination(let destination): selectDestination(destination)
        case .folder(let folder): openFolder(folder)
        case .starred: openStarred()
        }
    }
}

/// The sidebar's Starred row, with how many conversations it lists.
private struct StarredSidebarRow: View {
    @ObservedObject var model: StarredCountModel

    init(model: StarredCountModel?) {
        self.model = model ?? StarredCountModel()
    }

    var body: some View {
        Label("Starred", systemImage: "star")
            .symbolRenderingMode(.hierarchical)
            .badge(model.count ?? 0)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("sidebar.starred")
    }
}

/// A list row's checkbox: whether its message is ticked, how to change that, and the verb
/// VoiceOver reads before the row ("Include", or "Select" in the Mac list).
struct MailRowCheck {
    let isOn: Bool
    let toggle: () -> Void
    var title = "Include"

    /// The Mac list's bulk-selection checkbox for a row: shown on every row while any is
    /// selected; nil otherwise, or where the list has no bulk selection.
    static func bulkSelection(
        _ messageID: String, selectedIDs: Set<String>, selectRow: ((String, Bool) -> Void)?
    ) -> MailRowCheck? {
        guard !selectedIDs.isEmpty, let selectRow else { return nil }
        return MailRowCheck(isOn: selectedIDs.contains(messageID), toggle: { selectRow(messageID, false) }, title: "Select")
    }
}

/// What a click on a list row does, by the modifier keys held.
enum MailRowClick: Equatable {
    case open, toggle, extend

    /// ⌘-click toggles the row in the selection, ⇧-click selects up to it; a plain click opens.
    /// Without a bulk selection every click opens.
    static func resolve(command: Bool, shift: Bool, selects: Bool) -> MailRowClick {
        guard selects else { return .open }
        if command { return .toggle }
        if shift { return .extend }
        return .open
    }
}
