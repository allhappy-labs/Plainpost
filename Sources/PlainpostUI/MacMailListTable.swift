#if os(macOS)
import AppKit
import Combine
import QuartzCore
import SwiftUI

/// One row of the Mac mail list's table.
struct MacMailListItem: Identifiable, Equatable {
    enum Kind: Equatable {
        case mutedHeader
        case mutedSender(MutedSender)
        case message(MessageRowModel)
        /// A date group's header ("Today", "October"): painted, never live or selectable.
        case dateHeader(String)
        case footer
    }

    var isMessage: Bool {
        if case .message = kind { true } else { false }
    }

    let id: String
    let kind: Kind
    let height: CGFloat
    /// Everything else the row's look depends on (selected, ticked, the width class): a row
    /// whose kind and look are unchanged is left as it is when the list updates.
    var look: AnyHashable = 0
}

/// The Mac mail list: an `NSTableView` with fixed row heights whose cells host the SwiftUI
/// rows and are reused as they scroll. SwiftUI's `List` measured every row's height as it
/// came on screen and laid the whole window out again on every scrolled frame; a table with
/// known heights makes only the rows coming on screen, and scrolling never touches SwiftUI.
struct MacMailListTable: NSViewRepresentable {
    let controller: MacMailListTableController
    let items: [MacMailListItem]
    /// What the rows read from the environment (draft markers, the appearance): when it
    /// changes, every row is shown again.
    let environmentKey: AnyHashable
    let cell: (MacMailListItem) -> AnyView
    let onScroll: (MacMailListTableController.ScrollReport) -> Void
    let onScrollActivity: (Bool) -> Void
    let onMove: (MailboxRowMoveDirection) -> Void
    let onReturn: () -> Bool
    /// The focused row, which the table's own (invisible) selection follows, and what a
    /// selection made on the table (VoiceOver, a click on its edge) chooses.
    let selectedID: String?
    let onSelect: (String) -> Void
    /// A click on a row shown as a picture, with its modifier keys.
    let onActivate: (String, NSEvent.ModifierFlags) -> Void
    let accessibility: (MacMailListItem) -> (label: String, value: String)?
    /// How a row draws natively, or nil for one SwiftUI draws.
    let nativeLook: (MacMailListItem) -> MacMailRowNativePainter.Look?
    let quickActionFocus: MailboxRowQuickActionFocusCoordinator
    var headerOverlayInset: CGFloat = 0
    /// A palette or sheet covers the list: no row comes to life or draws hovered under it.
    var hoverSuppressed = false

    func makeNSView(context: Context) -> MacMailListContainerView {
        let container = MacMailListContainerView()
        let scrollView = controller.scrollView
        scrollView.frame = container.bounds
        scrollView.autoresizingMask = [.width, .height]
        container.addSubview(scrollView)
        return container
    }

    /// The list takes whatever it's offered: SwiftUI never asks the table its size.
    func sizeThatFits(_ proposal: ProposedViewSize, nsView: MacMailListContainerView, context: Context) -> CGSize? {
        CGSize(width: proposal.width ?? 400, height: proposal.height ?? 400)
    }

    func updateNSView(_ container: MacMailListContainerView, context: Context) {
        controller.onScroll = onScroll
        controller.onScrollActivity = onScrollActivity
        controller.onMove = onMove
        controller.onReturn = onReturn
        controller.onSelect = onSelect
        controller.onActivate = onActivate
        controller.accessibility = accessibility
        controller.nativeLook = nativeLook
        controller.headerOverlayInset = headerOverlayInset
        controller.hoverSuppressed = hoverSuppressed
        controller.observe(quickActionFocus)
        controller.apply(items: items, environment: context.environment, environmentKey: environmentKey, cell: cell)
        controller.select(selectedID)
    }
}

/// Owns the list's table, and what the list asks of it: where it is scrolled, scrolling to a
/// row or an offset, and the reports back as it scrolls.
@MainActor
final class MacMailListTableController: NSObject, NSTableViewDataSource, NSTableViewDelegate {
    struct ScrollReport {
        let contentOffsetY: Double
        /// The first row on screen, and where its top is in the viewport (0 or less).
        let topVisibleID: String?
        let topViewportOffset: Double
    }

    let scrollView: NSScrollView
    let tableView: MacMailTableView
    private(set) var items: [MacMailListItem] = []
    private var environment = EnvironmentValues()
    private var environmentKey: AnyHashable = 0
    private var cell: (MacMailListItem) -> AnyView = { _ in AnyView(EmptyView()) }
    /// A scroll asked for the rows `expecting` lists (the message rows, in order): it waits
    /// until the table shows them, so it never lands on the list before.
    private var pendingScroll: (expecting: [String], run: () -> Void)?
    private var settleTimer: Timer?
    private(set) var isScrolling = false

    /// Every scrolled frame: cheap, never into SwiftUI state.
    var onScroll: (ScrollReport) -> Void = { _ in }
    /// Scrolling started (true) or stopped for a moment (false).
    var onScrollActivity: (Bool) -> Void = { _ in }
    var onMove: (MailboxRowMoveDirection) -> Void = { _ in }
    var onReturn: () -> Bool = { false }
    var onSelect: (String) -> Void = { _ in }
    private var selectingFromList = false

    override init() {
        let table = MacMailTableView()
        let column = NSTableColumn(identifier: .init("mail"))
        column.resizingMask = .autoresizingMask
        table.addTableColumn(column)
        table.headerView = nil
        table.style = .plain
        table.intercellSpacing = .zero
        table.selectionHighlightStyle = .none
        table.backgroundColor = .clear
        table.usesAutomaticRowHeights = false
        table.columnAutoresizingStyle = .uniformColumnAutoresizingStyle
        table.focusRingType = .none
        table.allowsEmptySelection = true
        table.allowsMultipleSelection = false
        table.gridStyleMask = []
        table.setAccessibilityIdentifier("mailbox.list")
        tableView = table
        let scroll = NSScrollView()
        scroll.documentView = table
        scroll.hasVerticalScroller = true
        scroll.hasHorizontalScroller = false
        scroll.autohidesScrollers = true
        scroll.drawsBackground = false
        scroll.automaticallyAdjustsContentInsets = false
        scroll.contentInsets = NSEdgeInsetsZero
        scroll.contentView.postsBoundsChangedNotifications = true
        scrollView = scroll
        super.init()
        table.dataSource = self
        table.delegate = self
        table.controller = self
        NotificationCenter.default.addObserver(
            self, selector: #selector(boundsChanged(_:)),
            name: NSView.boundsDidChangeNotification, object: scroll.contentView
        )
    }

    // MARK: Rows

    /// Every message row is a picture of itself, which scrolls for free (a hosting view that
    /// moves makes SwiftUI work out its buttons again on every frame). The row under the
    /// pointer is drawn hovered at once; it becomes SwiftUI (`liveID`: its buttons, tooltips and
    /// context menu) when the pointer rests on it, when it's clicked in its controls or
    /// right-clicked, and when the keyboard asks for its label picker. Making a row live costs
    /// some 30 ms, too much for each row the pointer crosses.
    private var hoveredID: String?
    private var liveID: String?
    private var restTimer: Timer?
    private static let restDelay: TimeInterval = 0.15
    private var focusRequests: AnyCancellable?
    /// Hosting views not showing a row, kept for the next live row.
    private var spareHosts: [MacMailRowHostingView] = []
    private var snapshots: [String: (key: SnapshotKey, image: CGImage)] = [:]
    private var snapshotOrder: [String] = []
    private static let snapshotLimit = 110
    /// Counts content changes per row, so a stale picture is never shown.
    private var revisions: [String: Int] = [:]
    private var environmentRevision = 0
    /// Opens the row (or ⌘/⇧-selects it), as a click on the row does.
    var onActivate: (String, NSEvent.ModifierFlags) -> Void = { _, _ in }
    /// The row's spoken name and state, for a row shown as a picture.
    var accessibility: (MacMailListItem) -> (label: String, value: String)? = { _ in nil }
    var nativeLook: (MacMailListItem) -> MacMailRowNativePainter.Look? = { _ in nil }
    /// What a panel over the list's trailing side covers, which the date headers keep clear of.
    var headerOverlayInset: CGFloat = 0
    /// A palette or sheet covers the list: the row under the pointer is neither drawn hovered
    /// nor made live (the scrim over the list never ends a row's hover, and the pointer moving
    /// over the palette still reaches the table's tracking area).
    var hoverSuppressed = false {
        didSet {
            guard hoverSuppressed != oldValue else { return }
            if hoverSuppressed { hover(nil) } else { updateHoverFromPointer() }
        }
    }

    private let painter = MacMailRowPainter()
    /// The window's colour space, which the pictures are drawn in.
    private var displayColorSpace: CGColorSpace? {
        (tableView.window?.colorSpace ?? NSScreen.main?.colorSpace)?.cgColorSpace
    }

    private struct SnapshotKey: Equatable {
        let revision: Int
        let environment: Int
        let width: CGFloat
        let scale: CGFloat
        let hovered: Bool
    }

    func apply(
        items newItems: [MacMailListItem], environment: EnvironmentValues, environmentKey: AnyHashable,
        cell: @escaping (MacMailListItem) -> AnyView
    ) {
        self.environment = environment
        self.cell = cell
        let environmentChanged = environmentKey != self.environmentKey
        if environmentChanged {
            self.environmentKey = environmentKey
            environmentRevision += 1
        }
        let old = items
        let oldByID = Dictionary(old.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        for item in newItems {
            if let before = oldByID[item.id], before.kind == item.kind, before.look == item.look { continue }
            revisions[item.id, default: 0] += 1
        }
        items = newItems
        if old.map(\.id) == newItems.map(\.id) {
            if old.map(\.height) != newItems.map(\.height) {
                notingNewHeights(count: newItems.count)
            }
            // The usual update: the window redrew for something else. Only rows that changed
            // are shown again.
            reconfigureVisibleRows { row in
                environmentChanged || old[row].kind != newItems[row].kind || old[row].look != newItems[row].look
            }
        } else {
            let difference = newItems.map(\.id).difference(from: old.map(\.id))
            if !old.isEmpty, difference.count <= 24 {
                tableView.beginUpdates()
                let removals = IndexSet(difference.removals.map(Self.offset))
                let insertions = IndexSet(difference.insertions.map(Self.offset))
                if !removals.isEmpty { tableView.removeRows(at: removals, withAnimation: .effectFade) }
                if !insertions.isEmpty { tableView.insertRows(at: insertions, withAnimation: .effectFade) }
                tableView.endUpdates()
                reconfigureVisibleRows()
            } else if !old.isEmpty, !newItems.isEmpty {
                // Another list (a split tab): the cells on screen take the new rows in place,
                // which costs far less than making them again.
                tableView.noteNumberOfRowsChanged()
                let shared = min(old.count, newItems.count)
                if old.prefix(shared).map(\.height) != newItems.prefix(shared).map(\.height) {
                    tableView.noteHeightOfRows(withIndexesChanged: IndexSet(integersIn: 0..<newItems.count))
                }
                reconfigureVisibleRows()
            } else {
                tableView.reloadData()
            }
            let ids = Set(newItems.map(\.id))
            revisions = revisions.filter { ids.contains($0.key) }
        }
        runPendingScroll()
        schedulePrefetch()
    }

    /// The rows took another height (a panel opening beside the list changed their layout):
    /// the row at the top stays at the top, where it was, rather than the list's offset in points.
    private func notingNewHeights(count: Int) {
        let bounds = scrollView.contentView.bounds
        let top = tableView.row(at: NSPoint(x: 1, y: bounds.minY + 1))
        let offset = top >= 0 ? bounds.minY - tableView.rect(ofRow: top).minY : 0
        let fraction = top >= 0 ? offset / max(1, tableView.rect(ofRow: top).height) : 0
        tableView.noteHeightOfRows(withIndexesChanged: IndexSet(integersIn: 0..<count))
        guard top >= 0, top < count, bounds.minY > 0 else { return }
        tableView.layoutSubtreeIfNeeded()
        setOffset(tableView.rect(ofRow: top).minY + fraction * tableView.rect(ofRow: top).height)
    }

    private static func offset(_ change: CollectionDifference<String>.Change) -> Int {
        switch change {
        case let .insert(offset, _, _), let .remove(offset, _, _): offset
        }
    }

    /// Every row view the table has (on screen and the few it prepared beside), shown again.
    private func reconfigureVisibleRows(where changed: (Int) -> Bool = { _ in true }) {
        tableView.enumerateAvailableRowViews { rowView, row in
            guard items.indices.contains(row), changed(row),
                  let cell = rowView.view(atColumn: 0) as? MacMailListCellView else { return }
            show(items[row], in: cell)
        }
    }

    private func isLive(_ item: MacMailListItem) -> Bool {
        switch item.kind {
        case .message: item.id == liveID
        case .dateHeader: false
        case .mutedHeader, .mutedSender, .footer: true
        }
    }

    /// The keyboard's label picker opens on a row's Label button: that row comes to life.
    func observe(_ focus: MailboxRowQuickActionFocusCoordinator) {
        guard focusRequests == nil else { return }
        focusRequests = focus.$requestedLabelMessageID.sink { [weak self] id in
            guard let id else { return }
            DispatchQueue.main.async { self?.setLive(id) }
        }
    }

    private func setLive(_ id: String?) {
        guard id != liveID else { return }
        let previous = liveID
        liveID = id
        refresh(ids: [previous, id])
    }

    /// Shows `item` in `cell`: live, or as its picture.
    private func show(_ item: MacMailListItem, in cell: MacMailListCellView) {
        let wasLive = cell.host != nil
        cell.itemID = item.id
        if isLive(item) {
            let host = cell.host ?? takeHost()
            let start = MailPerfProbe.isEnabled ? CACurrentMediaTime() : 0
            host.rootView = self.cell(item)
            if MailPerfProbe.isEnabled { MailPerfProbe.cellStats.configure(CACurrentMediaTime() - start) }
            cell.showLive(host)
        } else {
            if wasLive, let host = cell.releaseHost() { returnHost(host) }
            let width = tableView.bounds.width
            // A row on screen is painted now. One the table prepared beyond the screen waits
            // for `prefetch`, which paints a few a frame: the table prepares rows in batches,
            // and painting a batch at once dropped frames.
            let onScreen = items.firstIndex { $0.id == item.id }.map { tableView.rect(ofRow: $0).intersects(scrollView.contentView.bounds) } ?? true
            if onScreen || hasSnapshot(for: item, width: width) {
                cell.showPicture(snapshot(for: item, width: width), accessibility: accessibility(item), isHeading: !item.isMessage)
            } else {
                cell.showPicture(nil, accessibility: accessibility(item), isHeading: !item.isMessage)
                schedulePrefetch()
            }
        }
    }

    private func takeHost() -> MacMailRowHostingView {
        if let host = spareHosts.popLast() { return host }
        let host = MacMailRowHostingView(rootView: AnyView(EmptyView()))
        // The cell gives the row its size; the row never asks the table for one.
        host.sizingOptions = []
        host.safeAreaRegions = []
        // A row brings nothing to the window's toolbar or title.
        host.sceneBridgingOptions = []
        host.translatesAutoresizingMaskIntoConstraints = true
        host.autoresizingMask = [.width, .height]
        return host
    }

    /// A hosting view out of the cells keeps the row it showed: the next live row is the same
    /// kind of view, which SwiftUI updates in place. Emptying it made the next one build the
    /// whole row again, some 30 ms.
    private func returnHost(_ host: MacMailRowHostingView) {
        host.rootView = AnyView(EmptyView())
    }

    /// The row drawn once by SwiftUI, as the live row draws it without the pointer over it.
    private func snapshot(for item: MacMailListItem, width: CGFloat) -> CGImage? {
        guard width > 0 else { return nil }
        let scale = tableView.window?.backingScaleFactor ?? NSScreen.main?.backingScaleFactor ?? 2
        let hovered = item.id == hoveredID
        let key = SnapshotKey(revision: revisions[item.id, default: 0], environment: environmentRevision, width: width,
                              scale: scale, hovered: hovered)
        if let cached = snapshots[item.id], cached.key == key { return cached.image }
        let start = MailPerfProbe.isEnabled ? CACurrentMediaTime() : 0
        let image: CGImage?
        if case .dateHeader(let title) = item.kind {
            image = MacMailRowNativePainter.paintHeader(
                title, overlayInset: headerOverlayInset, size: CGSize(width: width, height: item.height), scale: scale,
                appearance: tableView.effectiveAppearance, colorSpace: displayColorSpace
            )
        } else if case .message(let row) = item.kind, var look = nativeLook(item) {
            if hovered {
                look.hovered = true
                look.quickActions = true
            }
            image = MacMailRowNativePainter.paint(row, look: look, size: CGSize(width: width, height: item.height),
                                                  scale: scale, appearance: tableView.effectiveAppearance,
                                                  colorSpace: displayColorSpace)
            if MailPerfProbe.isEnabled { MailPerfProbe.cellStats.native(CACurrentMediaTime() - start) }
        } else {
            image = painter.paint(
                AnyView(self.cell(item).environment(\.self, environment)
                    .environment(\.mailAccessibilityPreviewOverrides,
                                 MailAccessibilityPreviewOverrides(hoveredMailboxRowID: hoverSuppressed
                                     ? MailAccessibilityPreviewOverrides.noHoveredRowID : hovered ? item.id : nil))),
                size: CGSize(width: width, height: item.height),
                appearance: tableView.effectiveAppearance
            )
            if MailPerfProbe.isEnabled { MailPerfProbe.cellStats.snapshot(CACurrentMediaTime() - start) }
        }
        guard let image else { return nil }
        snapshots[item.id] = (key, image)
        snapshotOrder.removeAll { $0 == item.id }
        snapshotOrder.append(item.id)
        if snapshotOrder.count > Self.snapshotLimit {
            for id in snapshotOrder.prefix(snapshotOrder.count - Self.snapshotLimit) { snapshots[id] = nil }
            snapshotOrder.removeFirst(snapshotOrder.count - Self.snapshotLimit)
        }
        return image
    }

    private var prefetchScheduled = false
    private var lastOffset: CGFloat = 0
    private var scrollingDown = true

    /// Paints the pictures of rows about to come on screen, ahead of time: up to a few
    /// milliseconds a turn of the run loop while the list scrolls (rows in its direction
    /// first), more while it's still.
    private func schedulePrefetch() {
        guard !prefetchScheduled else { return }
        prefetchScheduled = true
        // While still, in small chunks well apart: a frame on its way (a tab just chosen) is
        // never held up by more than one chunk.
        DispatchQueue.main.asyncAfter(deadline: .now() + (isScrolling ? 0 : 0.03)) { [weak self] in
            guard let self else { return }
            prefetchScheduled = false
            prefetch()
        }
    }

    private func prefetch() {
        let width = tableView.bounds.width
        guard width > 0, !items.isEmpty else { return }
        let visible = tableView.rows(in: scrollView.contentView.bounds)
        guard visible.length > 0 else { return }
        let ahead = 24, behind = 8
        let below = (visible.location + visible.length)..<min(items.count, visible.location + visible.length + (scrollingDown ? ahead : behind))
        let above = max(0, visible.location - (scrollingDown ? behind : ahead))..<visible.location
        let order = Array(visible.location..<(visible.location + visible.length))
            + (scrollingDown ? Array(below) + Array(above.reversed()) : Array(above.reversed()) + Array(below))
        let budget: CFTimeInterval = 0.004
        let start = CACurrentMediaTime()
        for row in order where items.indices.contains(row) {
            let item = items[row]
            switch item.kind {
            case .message, .dateHeader: break
            default: continue
            }
            guard !isLive(item), !hasSnapshot(for: item, width: width) else { continue }
            let image = snapshot(for: item, width: width)
            if let cell = tableView.view(atColumn: 0, row: row, makeIfNecessary: false) as? MacMailListCellView,
               cell.itemID == item.id, cell.host == nil {
                cell.showPicture(image, accessibility: accessibility(item), isHeading: !item.isMessage)
            }
            if CACurrentMediaTime() - start > budget {
                // While scrolling, the next frame's scroll asks again: one chunk a frame, or
                // chunks queued back to back would fill the frame between them.
                if !isScrolling { schedulePrefetch() }
                return
            }
        }
    }

    private func hasSnapshot(for item: MacMailListItem, width: CGFloat) -> Bool {
        guard let cached = snapshots[item.id] else { return false }
        return cached.key.revision == revisions[item.id, default: 0] && cached.key.environment == environmentRevision
            && cached.key.width == width && cached.key.hovered == (item.id == hoveredID)
    }

    /// A new width (the window resized, a panel opened beside the list): the pictures are
    /// drawn again at it.
    func widthChanged() {
        reconfigureVisibleRows()
    }

    /// The pointer is over `id`'s row now (nil: over none). Rows don't follow it while the
    /// list scrolls; the row under it comes to life when scrolling stops.
    func hover(_ id: String?) {
        let id = hoverSuppressed || tableView.window?.attachedSheet != nil ? nil : id
        guard id != hoveredID else { return }
        let previous = hoveredID
        hoveredID = id
        restTimer?.invalidate()
        restTimer = nil
        // The live row stays only while the pointer is on it (a menu or popover it opened
        // keeps it: the pointer leaving the table for one doesn't count).
        if let live = liveID, live != id {
            liveID = nil
            refresh(ids: [previous, id, live])
        } else {
            refresh(ids: [previous, id])
        }
        guard let id else { return }
        restTimer = Timer.scheduledTimer(withTimeInterval: Self.restDelay, repeats: false) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self, self.hoveredID == id, !self.isScrolling else { return }
                self.setLive(id)
            }
        }
    }


    private func refresh(ids: [String?]) {
        let wanted = Set(ids.compactMap { $0 })
        guard !wanted.isEmpty else { return }
        tableView.enumerateAvailableRowViews { rowView, row in
            guard items.indices.contains(row), wanted.contains(items[row].id),
                  let cell = rowView.view(atColumn: 0) as? MacMailListCellView else { return }
            show(items[row], in: cell)
        }
    }

    /// Makes the row under the pointer live, as it is when the list stops scrolling.
    func updateHoverFromPointer() {
        guard let window = tableView.window else { return hover(nil) }
        let point = tableView.convert(window.mouseLocationOutsideOfEventStream, from: nil)
        guard tableView.visibleRect.contains(point) else { return hover(nil) }
        let row = tableView.row(at: point)
        hover(items.indices.contains(row) && items[row].isMessage ? items[row].id : nil)
    }

    /// A click on a row shown as a picture.
    func activate(_ id: String, modifiers: NSEvent.ModifierFlags) {
        guard isMessage(id) else { return }
        onActivate(id, modifiers)
    }

    /// Whether `id` is a row a click opens or the pointer brings to life (a message).
    func isMessage(_ id: String) -> Bool {
        items.first { $0.id == id }?.isMessage == true
    }

    /// A click on a picture's controls, or a right-click for its menu: the row comes to life
    /// now, to take the click.
    func makeLive(_ id: String) {
        restTimer?.invalidate()
        setLive(id)
    }

    /// Whether a click at `x` (in `id`'s row) lands on one of its controls: the hover actions
    /// before the trailing cluster, which only the live row has. The cluster (its time) opens
    /// the row, as the rest of it does.
    func isControl(atX x: CGFloat, width: CGFloat, id: String) -> Bool {
        guard case .message(let row)? = items.first(where: { $0.id == id })?.kind else { return false }
        let scale = tableView.window?.backingScaleFactor ?? 2
        return MacMailRowNativePainter.quickActionsSpan(for: row, width: width, overlayInset: headerOverlayInset, scale: scale)
            .contains(x)
    }

    func numberOfRows(in tableView: NSTableView) -> Int { items.count }

    func tableView(_ tableView: NSTableView, heightOfRow row: Int) -> CGFloat {
        items.indices.contains(row) ? items[row].height : 1
    }

    func tableView(_ tableView: NSTableView, viewFor tableColumn: NSTableColumn?, row: Int) -> NSView? {
        guard items.indices.contains(row) else { return nil }
        let identifier = NSUserInterfaceItemIdentifier("MacMailListCell")
        let view = (tableView.makeView(withIdentifier: identifier, owner: nil) as? MacMailListCellView)
            ?? MacMailListCellView(identifier: identifier, controller: self)
        show(items[row], in: view)
        return view
    }

    func tableView(_ tableView: NSTableView, didRemove rowView: NSTableRowView, forRow row: Int) {
        // A cell going back to the reuse queue gives its hosting view back.
        if let cell = rowView.view(atColumn: 0) as? MacMailListCellView, let host = cell.releaseHost() {
            returnHost(host)
        }
    }

    func tableView(_ tableView: NSTableView, shouldSelectRow row: Int) -> Bool {
        guard items.indices.contains(row), case .message = items[row].kind else { return false }
        return true
    }

    /// The table's selection follows the list's focused row; it draws nothing.
    func select(_ id: String?) {
        let row = id.flatMap { id in items.firstIndex { $0.id == id } }
        guard row != (tableView.selectedRow >= 0 ? tableView.selectedRow : nil) else { return }
        selectingFromList = true
        if let row {
            tableView.selectRowIndexes(IndexSet(integer: row), byExtendingSelection: false)
        } else {
            tableView.deselectAll(nil)
        }
        selectingFromList = false
    }

    func tableViewSelectionDidChange(_ notification: Notification) {
        guard !selectingFromList, tableView.selectedRow >= 0, items.indices.contains(tableView.selectedRow) else { return }
        onSelect(items[tableView.selectedRow].id)
    }

    // MARK: Scrolling

    var contentOffsetY: CGFloat { scrollView.contentView.bounds.origin.y }

    /// Scrolls so the viewport's top is at `offsetY`, once the rows are there.
    func scroll(toOffset offsetY: CGFloat, expecting ids: [String]) {
        pendingScroll = (ids, { [weak self] in self?.setOffset(offsetY) })
        runPendingScroll()
    }

    /// Scrolls `id`'s row to the top, `viewportOffset` from it (0 or less: partly above).
    func scroll(toRow id: String, viewportOffset: CGFloat = 0, expecting ids: [String]) {
        pendingScroll = (ids, { [weak self] in
            guard let self, let row = items.firstIndex(where: { $0.id == id }) else { return }
            setOffset(tableView.rect(ofRow: row).minY - viewportOffset)
        })
        runPendingScroll()
    }

    private var messageIDs: [String] {
        items.compactMap { if case .message = $0.kind { $0.id } else { nil } }
    }

    /// Scrolls just enough to show `id`'s row, and the date header right above it, so moving
    /// up onto a group's first row shows what group it is.
    func reveal(_ id: String) {
        guard let row = items.firstIndex(where: { $0.id == id }) else { return }
        if row > 0, case .dateHeader = items[row - 1].kind {
            tableView.scrollRowToVisible(row - 1)
        }
        tableView.scrollRowToVisible(row)
    }

    private func runPendingScroll() {
        guard let pendingScroll, scrollView.contentView.bounds.height > 0,
              pendingScroll.expecting == messageIDs else { return }
        self.pendingScroll = nil
        tableView.layoutSubtreeIfNeeded()
        pendingScroll.run()
    }

    /// The window gave the list its size: a scroll asked for before it had one runs now.
    func didLayout() { runPendingScroll() }

    private func setOffset(_ y: CGFloat) {
        let clip = scrollView.contentView
        let maximum = max(0, tableView.frame.height - clip.bounds.height)
        clip.scroll(to: NSPoint(x: clip.bounds.origin.x, y: min(max(0, y), maximum)))
        scrollView.reflectScrolledClipView(clip)
    }

    func currentReport() -> ScrollReport {
        let bounds = scrollView.contentView.bounds
        let visible = tableView.rows(in: bounds)
        var topID: String?
        var topOffset: Double = 0
        // The first message on screen anchors the list: a date header (or the muted senders)
        // isn't a row the list restores to. Under a header at the top its offset is positive.
        let range = visible.location..<(visible.location + visible.length)
        if let top = range.first(where: { items.indices.contains($0) && items[$0].isMessage }) {
            topID = items[top].id
            topOffset = Double(tableView.rect(ofRow: top).minY - bounds.minY)
        }
        return ScrollReport(contentOffsetY: Double(bounds.minY), topVisibleID: topID, topViewportOffset: topOffset)
    }

    @objc private func boundsChanged(_ note: Notification) {
        let offset = scrollView.contentView.bounds.minY
        if offset != lastOffset { scrollingDown = offset > lastOffset }
        lastOffset = offset
        schedulePrefetch()
        if !isScrolling {
            isScrolling = true
            onScrollActivity(true)
        }
        onScroll(currentReport())
        settleTimer?.invalidate()
        settleTimer = Timer.scheduledTimer(withTimeInterval: 0.15, repeats: false) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self else { return }
                self.isScrolling = false
                self.onScrollActivity(false)
                self.updateHoverFromPointer()
            }
        }
    }
}

/// Holds the list's scroll view apart from SwiftUI's layout: nothing inside it (a row coming
/// on screen, the scroller) asks the window's SwiftUI views to lay out again.
final class MacMailListContainerView: NSView {
    override var intrinsicContentSize: NSSize { NSSize(width: NSView.noIntrinsicMetric, height: NSView.noIntrinsicMetric) }
    override func invalidateIntrinsicContentSize() {}
    override var fittingSize: NSSize { .zero }
}

/// The list's table: ↑/↓ and Return act on the list as the SwiftUI list's move commands did,
/// and the pointer brings the row under it to life.
final class MacMailTableView: NSTableView {
    weak var controller: MacMailListTableController?
    private var pointerArea: NSTrackingArea?
    private var lastWidth: CGFloat = 0

    override func keyDown(with event: NSEvent) {
        let modifiers = event.modifierFlags.intersection([.command, .option, .control, .shift])
        if modifiers.isEmpty, let controller {
            switch event.specialKey {
            case .upArrow?: controller.onMove(.up); return
            case .downArrow?: controller.onMove(.down); return
            case .carriageReturn?, .enter?: if controller.onReturn() { return }
            default: break
            }
        }
        super.keyDown(with: event)
    }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let pointerArea { removeTrackingArea(pointerArea) }
        let area = NSTrackingArea(rect: .zero, options: [.mouseMoved, .mouseEnteredAndExited, .activeInActiveApp, .inVisibleRect], owner: self)
        addTrackingArea(area)
        pointerArea = area
    }

    override func mouseMoved(with event: NSEvent) {
        super.mouseMoved(with: event)
        guard let controller, !controller.isScrolling else { return }
        let row = row(at: convert(event.locationInWindow, from: nil))
        controller.hover(controller.items.indices.contains(row) && controller.items[row].isMessage ? controller.items[row].id : nil)
    }

    override func mouseExited(with event: NSEvent) {
        super.mouseExited(with: event)
        // A context menu takes the pointer away while it shows: the row stays live under it.
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.2) { [weak self] in
            guard let self, let controller, RunLoop.current.currentMode != .eventTracking else { return }
            controller.updateHoverFromPointer()
        }
    }

    override func layout() {
        super.layout()
        if bounds.width != lastWidth {
            lastWidth = bounds.width
            controller?.widthChanged()
        }
        controller?.didLayout()
    }

    // The rows draw their own selection and hover.
    override func drawGrid(inClipRect clipRect: NSRect) {}
}

/// Draws rows into pictures with one offscreen hosting view, re-rooted for each row: far
/// cheaper than a new `ImageRenderer` (a new SwiftUI graph) per row.
@MainActor
final class MacMailRowPainter {
    private let window: NSWindow
    private let host = MacMailPainterHostingView(rootView: AnyView(EmptyView()))

    init() {
        window = NSWindow(contentRect: NSRect(x: -10_000, y: -10_000, width: 400, height: 40),
                          styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.isOpaque = false
        window.backgroundColor = .clear
        host.sizingOptions = []
        host.safeAreaRegions = []
        host.sceneBridgingOptions = []
        window.contentView = host
    }

    func paint(_ content: AnyView, size: CGSize, appearance: NSAppearance) -> CGImage? {
        window.appearance = appearance
        if window.frame.size != size { window.setContentSize(size) }
        host.frame = NSRect(origin: .zero, size: size)
        host.rootView = content
        host.layoutSubtreeIfNeeded()
        guard let rep = host.bitmapImageRepForCachingDisplay(in: host.bounds) else { return nil }
        host.cacheDisplay(in: host.bounds, to: rep)
        return rep.cgImage
    }
}

/// A reused cell: a picture of its row, or the row itself (a hosting view) while it's live.
final class MacMailListCellView: NSTableCellView {
    private(set) var host: MacMailRowHostingView?
    var itemID: String?
    private weak var controller: MacMailListTableController?
    private var spoken: (label: String, value: String)?
    /// The picture is a date header: spoken as a heading, not a button.
    private var spokenAsHeading = false

    init(identifier: NSUserInterfaceItemIdentifier, controller: MacMailListTableController) {
        self.controller = controller
        super.init(frame: .zero)
        self.identifier = identifier
        wantsLayer = true
        layerContentsRedrawPolicy = .never
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError() }

    override var wantsUpdateLayer: Bool { true }
    override func updateLayer() {}

    func showLive(_ host: MacMailRowHostingView) {
        layer?.contents = nil
        spoken = nil
        if host.superview !== self {
            host.frame = bounds
            addSubview(host)
        }
        self.host = host
    }

    func showPicture(_ image: CGImage?, accessibility: (label: String, value: String)?, isHeading: Bool = false) {
        layer?.contents = image
        layer?.contentsGravity = .resize
        spoken = accessibility
        spokenAsHeading = isHeading
    }

    /// Takes the hosting view out of the cell, for another live row.
    func releaseHost() -> MacMailRowHostingView? {
        guard let host else { return nil }
        host.removeFromSuperview()
        self.host = nil
        return host
    }

    override func mouseDown(with event: NSEvent) {
        guard host == nil, let itemID, let controller, controller.isMessage(itemID) else { return super.mouseDown(with: event) }
        let x = convert(event.locationInWindow, from: nil).x
        guard controller.isControl(atX: x, width: bounds.width, id: itemID) else {
            return controller.activate(itemID, modifiers: event.modifierFlags)
        }
        controller.makeLive(itemID)
        guard let host else { return }
        host.layoutSubtreeIfNeeded()
        window?.sendEvent(event)
    }

    override func rightMouseDown(with event: NSEvent) {
        guard host == nil, let itemID, let controller, controller.isMessage(itemID) else { return super.rightMouseDown(with: event) }
        controller.makeLive(itemID)
        guard let host else { return super.rightMouseDown(with: event) }
        host.layoutSubtreeIfNeeded()
        window?.sendEvent(event)
    }

    // A picture speaks for its row; a live row's own elements do.
    override func isAccessibilityElement() -> Bool { host == nil && spoken != nil }
    override func accessibilityRole() -> NSAccessibility.Role? {
        guard host == nil, spoken != nil else { return super.accessibilityRole() }
        return spokenAsHeading ? .staticText : .button
    }
    override func accessibilityRoleDescription() -> String? {
        host == nil && spoken != nil && spokenAsHeading ? "heading" : super.accessibilityRoleDescription()
    }
    override func accessibilityLabel() -> String? { host == nil ? spoken?.label : super.accessibilityLabel() }
    override func accessibilityValue() -> Any? { host == nil ? spoken?.value : super.accessibilityValue() }
    override func accessibilityChildren() -> [Any]? { host == nil && spoken != nil ? [] : super.accessibilityChildren() }
    override func accessibilityPerformPress() -> Bool {
        guard host == nil, !spokenAsHeading, let itemID, let controller else { return super.accessibilityPerformPress() }
        controller.activate(itemID, modifiers: [])
        return true
    }
}

/// The painter's hosting view; counts its layouts while the performance probe is on.
final class MacMailPainterHostingView: NSHostingView<AnyView> {
    override func layout() {
        guard MailPerfProbe.isEnabled else { return super.layout() }
        let start = CACurrentMediaTime()
        super.layout()
        MailPerfProbe.cellStats.painterLayout(CACurrentMediaTime() - start)
    }
}

/// The cells' hosting view; times its layouts while the performance probe is on.
final class MacMailRowHostingView: NSHostingView<AnyView> {
    override func layout() {
        guard MailPerfProbe.isEnabled else { return super.layout() }
        let start = CACurrentMediaTime()
        super.layout()
        MailPerfProbe.cellStats.layout(CACurrentMediaTime() - start)
    }
}
#endif
