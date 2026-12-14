#if os(macOS)
import SwiftUI

/// The Mac window's sidebar column: the rail, with the folder drawer beside it while the drawer
/// is pinned. The column keeps the layout's width exactly; the split view's own sidebar toggle
/// is gone, since ⌘⌥S and the drawer's pin show and hide the folders.
struct MailShellSidebar<Drawer: View>: View {
    let layout: MailShellLayout
    let rail: MailRail
    let drawer: Drawer
    /// Whether the column paints its own surfaces and its 1 pt edge to the work area (the Mac
    /// shell's plain stack); a split view's sidebar column leaves both to the split view.
    var drawsChrome = false

    init(layout: MailShellLayout, rail: MailRail, drawer: Drawer, drawsChrome: Bool = false) {
        self.layout = layout
        self.rail = rail
        self.drawer = drawer
        self.drawsChrome = drawsChrome
    }

    var body: some View {
        let width = layout.sidebarWidth
        MailShellSidebarColumn(layout: layout, rail: rail, drawer: drawer, drawsChrome: drawsChrome)
            .mailTitleBarBand()
            .frame(width: width + (drawsChrome ? 1 : 0), alignment: .leading)
            .frame(maxHeight: .infinity)
            .navigationSplitViewColumnWidth(min: width, ideal: width, max: width)
            .background(SplitColumnThickness(width: width))
            .toolbar(removing: .sidebarToggle)
    }
}

/// The sidebar column under the window's title bar band. The band itself, over the rail and the
/// pinned drawer, is the work area's surface with no edge in it, so the traffic lights sit on one
/// clean strip across the window's top, as Superhuman's do; the rail's chrome level, the drawer's
/// raised level and their edges start under it.
private struct MailShellSidebarColumn<Drawer: View>: View {
    let layout: MailShellLayout
    let rail: MailRail
    let drawer: Drawer
    let drawsChrome: Bool
    @Environment(\.mailTitleBarInset) private var titleBarInset

    var body: some View {
        HStack(spacing: 0) {
            rail
                .padding(.top, titleBarInset)
            if layout.showsPinnedDrawer {
                drawer
                    .frame(width: PlainpostTokens.Shell.drawerWidth)
                    .frame(maxHeight: .infinity)
                    // The raised level beside the chrome rail: its edge is the tone change.
                    .background(PlainpostTokens.Palette.raisedSurface.ignoresSafeArea(edges: .bottom))
                    .overlay(alignment: .leading) {
                        Rectangle()
                            .fill(PlainpostTokens.Palette.hairline)
                            .frame(width: 1)
                            .ignoresSafeArea(edges: .bottom)
                    }
                    .padding(.top, titleBarInset)
            }
            if drawsChrome {
                // Where the column meets the work area: tone alone in the dark.
                Rectangle()
                    .fill(PlainpostTokens.Palette.hairline)
                    .frame(width: 1)
                    .padding(.top, titleBarInset)
                    .ignoresSafeArea(edges: titleBarInset > 0 ? .bottom : [.top, .bottom])
            }
        }
        .frame(width: layout.sidebarWidth + (drawsChrome ? 1 : 0), alignment: .leading)
        .frame(maxHeight: .infinity)
        // With the folders pinned, "Plainpost" in the band after the traffic lights, over them.
        .overlay(alignment: .topLeading) {
            if layout.showsPinnedDrawer { MailTitleBarWordmark() }
        }
        .background(alignment: .top) {
            if drawsChrome {
                VStack(spacing: 0) {
                    PlainpostTokens.Palette.canvas.frame(height: titleBarInset)
                    PlainpostTokens.Palette.chromeSurface
                }
                .ignoresSafeArea()
            }
        }
    }
}

/// Holds the split view column this view sits in at exactly `width`. SwiftUI keeps a sidebar
/// column at least 140pt wide whatever its column width asks, which the rail alone is not.
/// Verified on macOS 27.0.1 with the Swift 6.4 toolchain (MacShellHostedTests).
private struct SplitColumnThickness: NSViewRepresentable {
    let width: CGFloat

    func makeNSView(context: Context) -> ThicknessView { ThicknessView() }
    func updateNSView(_ view: ThicknessView, context: Context) {
        view.width = width
        view.apply()
    }

    final class ThicknessView: NSView {
        var width: CGFloat = 0

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            apply()
        }

        /// Again after each layout: on the first pass the split view may not be in the window
        /// yet, and `apply` stops once the column is at `width`.
        override func layout() {
            super.layout()
            apply()
        }

        /// After this layout pass, when the split view has its items.
        func apply() {
            DispatchQueue.main.async { [weak self] in
                guard let self, let window = self.window, let (controller, item) = self.splitItem() else { return }
                // By now SwiftUI may have taken the split view out of the window (leaving
                // Settings for a mailbox replaces it): moving its divider then throws.
                guard controller.view.window === window, controller.splitView.window === window,
                      controller.splitView.arrangedSubviews.allSatisfy({ $0.window === window })
                else { return }
                // SwiftUI may already have set the limits from the column width and still left
                // the column at its 140pt floor, so the column's actual width is checked too.
                // The column, not the item's view: SwiftUI centres a narrower view in it.
                let index = controller.splitViewItems.firstIndex(of: item)
                let actual = index.flatMap { controller.splitView.arrangedSubviews.indices.contains($0)
                    ? controller.splitView.arrangedSubviews[$0].frame.width : nil } ?? item.viewController.view.frame.width
                guard item.minimumThickness != self.width || item.maximumThickness != self.width
                    || abs(actual - self.width) > 0.5 else { return }
                item.minimumThickness = self.width
                item.maximumThickness = self.width
                // The rail always shows.
                item.canCollapse = false
                if let index = controller.splitViewItems.firstIndex(of: item),
                   index < controller.splitViewItems.count - 1 {
                    controller.splitView.setPosition(self.width, ofDividerAt: index)
                }
            }
        }

        /// The split view item whose view holds this one.
        private func splitItem() -> (NSSplitViewController, NSSplitViewItem)? {
            var ancestor = superview
            while let current = ancestor {
                if let split = current as? NSSplitView, let controller = split.delegate as? NSSplitViewController {
                    let item = controller.splitViewItems.first { isDescendant(of: $0.viewController.view) }
                    return item.map { (controller, $0) }
                }
                ancestor = current.superview
            }
            return nil
        }
    }
}

/// The folder drawer's frame: a header with the pin, over the folders.
struct MailDrawer<Content: View>: View {
    @AppStorage(MailShellLayout.drawerPinnedKey) private var pinned = false
    /// The drawer is pinned, but floats because the window is too narrow to pin it.
    let pinnedButTooNarrow: Bool
    let content: Content

    init(pinnedButTooNarrow: Bool = false, @ViewBuilder content: () -> Content) {
        self.pinnedButTooNarrow = pinnedButTooNarrow
        self.content = content()
    }

    /// The pin's help: what clicking it does, and why a pinned drawer floats in a narrow window.
    static func pinHelp(pinned: Bool, pinnedButTooNarrow: Bool) -> String {
        guard pinned else { return "Pin Folders" }
        return pinnedButTooNarrow
            ? "Folders are pinned, but the window is too narrow to show them beside the mail. Click to unpin."
            : "Unpin Folders"
    }

    /// The content's top row holds the account picker (`MailDrawerList`); the pin sits at its
    /// trailing end, a grey header button like the list header's.
    var body: some View {
        content
            .overlay(alignment: .topTrailing) {
                Button {
                    pinned.toggle()
                } label: {
                    // The rows' glyph size, centred on the counts column below it.
                    Image(systemName: pinned ? "pin.fill" : "pin")
                        .font(MailDrawerMetrics.iconFont)
                        .frame(width: MailHeaderMetrics.controlSize, height: MailHeaderMetrics.controlSize)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plainpostIcon(.tile))
                .frame(height: MailDrawerMetrics.headerHeight)
                .padding(.trailing, MailDrawerMetrics.pinTrailingPadding)
                .help(Self.pinHelp(pinned: pinned, pinnedButTooNarrow: pinnedButTooNarrow))
                .accessibilityLabel(pinned ? "Unpin Folders" : "Pin Folders")
                .accessibilityIdentifier("shell.drawer.pin")
            }
            .accessibilityElement(children: .contain)
            .accessibilityLabel("Folders")
            .accessibilityIdentifier("shell.drawer")
    }
}

/// The floating drawer at the overlay level: a sheet over the window's leading edge, set apart
/// by its own edge (a 1 pt hairline and a shadow cast sideways onto the mail) over the
/// overlays' one scrim (`Elevation.scrimOpacity`, no blur). The pinned drawer stays a side
/// layer (`sideSurface`).
enum MailDrawerOverlayStyle {
    /// The palettes' scrim, so every overlay dims the window the same way.
    static func scrimOpacity(_ scheme: ColorScheme) -> Double { PlainpostTokens.Elevation.scrimOpacity(scheme) }
    static func shadowOpacity(_ scheme: ColorScheme) -> Double { scheme == .dark ? 0.55 : 0.16 }
    /// A soft edge shadow, 6 0 40 in CSS terms: SwiftUI's radius is about half a CSS blur.
    static let shadowRadius: CGFloat = 20
    static let shadowX: CGFloat = 6
    /// The hairline on its trailing edge: one point, the overlays' stroke (a lit edge in the
    /// dark, a quiet line in the light).
    static let edgeWidth: CGFloat = 1
    static func edgeColor(_ scheme: ColorScheme) -> Color {
        scheme == .dark ? Color.white.opacity(0.14) : PlainpostTokens.Elevation.overlayStroke(.light)
    }

    /// How far the window's content moves aside for the drawer, when it pushes: the rail goes
    /// under the drawer and the list starts at the drawer's edge, whole, its senders and date
    /// headers in view (r8: covering the list's leading columns read as a broken list). The
    /// content narrows rather than slides, so its trailing side stays in the window (r9: slid
    /// whole, the context column ran off the edge); the context column folds away meanwhile
    /// (`MailContextColumn.workAreaWidth`).
    static var push: CGFloat { MailContextColumn.floatingDrawerPush }
}

/// The unpinned drawer, floating over the leading edge of the window. With `pushes`, the
/// content narrows by `MailDrawerOverlayStyle.push` beside it, undimmed, so nothing of the list
/// is covered and nothing runs off the window's trailing edge. ↑↓ move a cursor through its rows and ↩ opens one
/// (`MailDrawerKeyCursor`); Esc, a click outside it, or a selection in it (the root closes it
/// then) puts it away.
struct MailDrawerOverlay<Drawer: View>: ViewModifier {
    @Binding var isPresented: Bool
    var pushes = false
    /// The hint strip's height at the window's foot, left out of the scrim: it shows the
    /// drawer's own keys while it is open (`HintContext.drawer`).
    var scrimBottomClearance: CGFloat = 0
    let drawer: () -> Drawer
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides
    @State private var keyCursor = MailDrawerKeyCursor()

    func body(content: Content) -> some View {
        content
            .environment(\.mailDrawerOverlayShown, isPresented)
            // Behind the drawer the mail is out of play, dimmed (no blur): no row comes to life
            // or shows its actions under the pointer (the scrim never ends a row's hover).
            .environment(
                \.mailAccessibilityPreviewOverrides,
                isPresented ? previewOverrides.suppressingRowHover() : previewOverrides
            )
            .overlay {
                // Over all of the mail, the list's header in the title bar band too, it takes the
                // click outside the drawer, which closes it. A scrim only over mail the drawer
                // covers: mail merely moved aside stays at full strength (r9: a pushed and dimmed
                // list read as disabled); the drawer's hairline and shadow are its edge.
                if isPresented {
                    VStack(spacing: 0) {
                        Color.black.opacity(pushes ? 0 : MailDrawerOverlayStyle.scrimOpacity(colorScheme))
                            .contentShape(Rectangle())
                            .onTapGesture { isPresented = false }
                        Color.clear.frame(height: scrimBottomClearance)
                    }
                    .ignoresSafeArea(edges: .top)
                    .accessibilityHidden(true)
                    .transition(.opacity)
                }
            }
            .padding(.leading, pushes && isPresented ? MailDrawerOverlayStyle.push : 0)
            .overlay(alignment: .leading) {
                ZStack(alignment: .leading) {
                    if isPresented {
                        drawer()
                            .environment(keyCursor)
                            // Its rows start under the title bar band, where the pinned drawer's do;
                            // the band above them carries the wordmark, as the pinned drawer's does.
                            .mailUnderTitleBarBand(showsWordmark: true)
                            .frame(width: PlainpostTokens.Shell.drawerWidth)
                            .frame(maxHeight: .infinity)
                            .overlay(alignment: .trailing) {
                                Rectangle()
                                    .fill(MailDrawerOverlayStyle.edgeColor(colorScheme))
                                    .frame(width: MailDrawerOverlayStyle.edgeWidth)
                                    .ignoresSafeArea()
                            }
                            // The overlay surface, its real edge over the mail cast sideways onto
                            // it. Only the surface casts it, not the rows' text.
                            .background {
                                Rectangle()
                                    .fill(PlainpostTokens.Elevation.overlaySurface(colorScheme))
                                    .ignoresSafeArea()
                                    .shadow(color: .black.opacity(MailDrawerOverlayStyle.shadowOpacity(colorScheme)),
                                            radius: MailDrawerOverlayStyle.shadowRadius,
                                            x: MailDrawerOverlayStyle.shadowX, y: 0)
                            }
                            .transition(.move(edge: .leading).combined(with: .opacity))
                        keys
                    }
                }
            }
            .onChange(of: isPresented) { _, shown in if shown { keyCursor.reset() } }
            // The drawer, its scrim and the push animate together.
            .animation(.snappy, value: isPresented)
    }

    /// The drawer's keys, as the hint strip lists them (`HintContext.drawer`): window key
    /// equivalents, so they reach the drawer whatever has the keyboard behind it.
    private var keys: some View {
        ZStack {
            Button("Close Folders") { isPresented = false }
                .keyboardShortcut(.cancelAction)
            Button("Previous Folder") { keyCursor.move(by: -1) }
                .keyboardShortcut(.upArrow, modifiers: [])
            Button("Next Folder") { keyCursor.move(by: 1) }
                .keyboardShortcut(.downArrow, modifiers: [])
            Button("Open Folder") {
                keyCursor.openCursor()
                isPresented = false
            }
            .keyboardShortcut(.return, modifiers: [])
        }
        .opacity(0)
        .frame(width: 0, height: 0)
        .accessibilityHidden(true)
    }
}

/// The window state the shell follows: the window's width, the floating drawer closing after a
/// selection (or once the drawer pins), and the last mail the list showed (a destination, a
/// folder or Starred) for the rail's Mail.
struct MailShellTracking: ViewModifier {
    @Binding var windowWidth: CGFloat
    @Binding var drawerOverlayPresented: Bool
    @Binding var railMailSelection: MailDrawerItem
    let selection: MailDrawerItem
    /// The account scope's raw value; picking an account moves the list to its inbox.
    let scopeRawValue: String
    let showsPinnedDrawer: Bool

    /// What the floating drawer follows: the row the list shows, in which account scope.
    struct DrawerFocus: Equatable {
        let selection: MailDrawerItem
        let scopeRawValue: String
    }

    func body(content: Content) -> some View {
        content
            .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { windowWidth = $0 }
            .onChange(of: DrawerFocus(selection: selection, scopeRawValue: scopeRawValue), initial: true) { old, new in
                if Self.closesFloatingDrawer(from: old, to: new) { drawerOverlayPresented = false }
                if Self.isMail(new.selection) { railMailSelection = new.selection }
            }
            .onChange(of: showsPinnedDrawer) { _, pinned in
                if pinned { drawerOverlayPresented = false }
            }
    }

    /// A pick of a mailbox or folder closes the floating drawer. Picking an account keeps it
    /// open, though the list moves to that account's inbox, so a folder can be picked next.
    static func closesFloatingDrawer(from old: DrawerFocus, to new: DrawerFocus) -> Bool {
        old.scopeRawValue == new.scopeRawValue
    }

    /// Whether the list shows mail: a folder, Starred, Done, or a mailbox destination.
    static func isMail(_ item: MailDrawerItem) -> Bool {
        switch item {
        case .destination(let destination): destination.workAreaKind == .mailbox
        case .folder, .starred, .done, .muted, .label, .notSent: true
        case .unavailable: false
        }
    }
}

extension View {
    /// Shows `drawer` floating over this view's leading edge while `isPresented`.
    func mailDrawerOverlay<Drawer: View>(
        isPresented: Binding<Bool>, pushes: Bool = false, scrimBottomClearance: CGFloat = 0,
        @ViewBuilder drawer: @escaping () -> Drawer
    ) -> some View {
        modifier(MailDrawerOverlay(isPresented: isPresented, pushes: pushes, scrimBottomClearance: scrimBottomClearance,
                                   drawer: drawer))
    }
}
#endif
