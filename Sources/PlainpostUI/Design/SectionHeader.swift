import SwiftUI

/// A section's header inside a page, panel or list: `Typography.sectionHeader` in secondary,
/// a quiet divider rather than a heading, with an optional trailing control (a count, a ⌄).
struct SectionHeader<Trailing: View>: View {
    let title: String
    @ViewBuilder var trailing: () -> Trailing

    init(_ title: String, @ViewBuilder trailing: @escaping () -> Trailing) {
        self.title = title
        self.trailing = trailing
    }

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            Text(title)
                .font(PlainpostTokens.Typography.sectionHeader)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .lineLimit(1)
                .accessibilityAddTraits(.isHeader)
            if Trailing.self != EmptyView.self {
                Spacer(minLength: PlainpostTokens.Spacing.s)
                trailing()
            }
        }
    }
}

extension SectionHeader where Trailing == EmptyView {
    init(_ title: String) {
        self.init(title) { EmptyView() }
    }
}

/// A sheet's or dialog's heading: the one `Typography.sheetTitle`, an optional secondary line
/// under it, and an optional ✕ at the trailing edge.
struct SheetHeader: View {
    let title: String
    var subtitle: String? = nil
    var close: (() -> Void)? = nil
    var identifier: String? = nil

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                Text(title)
                    .font(PlainpostTokens.Typography.sheetTitle)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier(identifier ?? "")
                if let subtitle {
                    Text(subtitle)
                        .font(PlainpostTokens.Typography.callout)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if let close {
                Button(action: close) { PlainpostIconGlyph(systemImage: "xmark") }
                    .buttonStyle(.plainpostIcon(.tile))
                    .keyboardShortcut(.cancelAction)
                    .help("Close")
                    .accessibilityLabel("Close")
            }
        }
    }
}

/// How a sheet closes: a ✕ "Close" on the trailing edge (the default); the same ✕ on the
/// leading edge when the sheet has a primary action of its own there; or a "Cancel" that drops
/// what was chosen.
public enum PlainpostSheetClose: Equatable, Sendable {
    case close, closeLeading, cancel
}

/// The iPhone's sheet shell, one for every sheet: a navigation stack with the inline title,
/// the close control on the trailing edge (Cancel on the leading, as the system's), the
/// sheet's own toolbar items, and its detents. On the Mac, where a sheet is a window's, it is
/// the `SheetHeader` over the content.
struct PlainpostSheet<Content: View, Toolbar: ToolbarContent>: View {
    let title: String
    var close: PlainpostSheetClose = .close
    var closeIdentifier: String? = nil
    var detents: Set<PresentationDetent> = [.medium, .large]
    /// The detent the sheet is at, when its owner moves it (a fitted height that changes); nil leaves it to the user.
    var detentSelection: Binding<PresentationDetent>? = nil
    var dragIndicator: Visibility = .automatic
    let onClose: () -> Void
    @ViewBuilder var content: () -> Content
    var toolbar: () -> Toolbar
    var hasToolbar = true

    init(
        _ title: String, close: PlainpostSheetClose = .close, closeIdentifier: String? = nil,
        detents: Set<PresentationDetent> = [.medium, .large], detentSelection: Binding<PresentationDetent>? = nil,
        dragIndicator: Visibility = .automatic,
        onClose: @escaping () -> Void, @ViewBuilder content: @escaping () -> Content,
        @ToolbarContentBuilder toolbar: @escaping () -> Toolbar
    ) {
        self.title = title
        self.close = close
        self.closeIdentifier = closeIdentifier
        self.detents = detents
        self.detentSelection = detentSelection
        self.dragIndicator = dragIndicator
        self.onClose = onClose
        self.content = content
        self.toolbar = toolbar
    }

    var body: some View {
        #if os(iOS)
        NavigationStack {
            content()
                .navigationTitle(title)
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    switch close {
                    case .close:
                        ToolbarItem(placement: .topBarTrailing) {
                            Button("Close", systemImage: "xmark", action: onClose)
                                .accessibilityIdentifier(closeIdentifier ?? "sheet.close")
                        }
                    case .closeLeading:
                        ToolbarItem(placement: .topBarLeading) {
                            Button("Close", systemImage: "xmark", action: onClose)
                                .accessibilityIdentifier(closeIdentifier ?? "sheet.close")
                        }
                    case .cancel:
                        ToolbarItem(placement: .cancellationAction) {
                            Button("Cancel", action: onClose)
                                .accessibilityIdentifier(closeIdentifier ?? "sheet.cancel")
                        }
                    }
                    if hasToolbar { toolbar() }
                }
        }
        .modifier(SheetDetents(detents: detents, selection: detentSelection))
        .presentationDragIndicator(dragIndicator)
        #else
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            SheetHeader(title: title, close: onClose)
            content()
        }
        .padding(PlainpostTokens.Spacing.xl)
        #endif
    }
}

#if os(iOS)
/// A sheet's detents, at the owner's chosen one when it has one.
private struct SheetDetents: ViewModifier {
    let detents: Set<PresentationDetent>
    let selection: Binding<PresentationDetent>?

    func body(content: Content) -> some View {
        if let selection {
            content.presentationDetents(detents, selection: selection)
        } else {
            content.presentationDetents(detents)
        }
    }
}
#endif

extension PlainpostSheet where Toolbar == ToolbarItem<Void, EmptyView> {
    init(
        _ title: String, close: PlainpostSheetClose = .close, closeIdentifier: String? = nil,
        detents: Set<PresentationDetent> = [.medium, .large], detentSelection: Binding<PresentationDetent>? = nil,
        dragIndicator: Visibility = .automatic,
        onClose: @escaping () -> Void, @ViewBuilder content: @escaping () -> Content
    ) {
        self.title = title
        self.close = close
        self.closeIdentifier = closeIdentifier
        self.detents = detents
        self.detentSelection = detentSelection
        self.dragIndicator = dragIndicator
        self.onClose = onClose
        self.content = content
        self.toolbar = { ToolbarItem(placement: .automatic) { EmptyView() } }
        self.hasToolbar = false
    }
}
