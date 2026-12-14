import SwiftUI

enum MailboxCanvasSurfaceRole: Equatable, Sendable {
    case workArea

    var color: Color {
        switch self {
        case .workArea:
            PlainpostTokens.Palette.canvas
        }
    }
}

enum MailboxCanvasLayout {
    static let maximumWidth: CGFloat = .infinity
    static let maximumHeight: CGFloat = .infinity
    static let listBackgroundVisibility: Visibility = .hidden
    static let surfaceRole: MailboxCanvasSurfaceRole = .workArea
    static let emptyStateMaximumWidth: CGFloat = .infinity
    static let emptyStateMaximumHeight: CGFloat = .infinity
    #if os(macOS)
    /// The Mac reader's column, padding included; the conversation header shares it.
    static let readerContentMaximumWidth: CGFloat = PlainpostTokens.Shell.readerColumnWidth
    #else
    static let readerContentMaximumWidth: CGFloat = .infinity
    #endif
    static let readerColumnMaximumWidth: CGFloat = .infinity
}

extension View {
    func mailboxCanvas() -> some View {
        MailboxCanvas(
            content: self,
            maximumWidth: MailboxCanvasLayout.maximumWidth
        )
    }

    func mailboxReaderCanvas() -> some View {
        MailboxCanvas(
            content: self,
            maximumWidth: MailboxCanvasLayout.readerColumnMaximumWidth
        )
    }

    func mailboxListCanvas() -> some View {
        MailboxListCanvas(content: self)
    }

    func mailboxEmptyStateFrame() -> some View {
        frame(
            maxWidth: MailboxCanvasLayout.emptyStateMaximumWidth,
            maxHeight: MailboxCanvasLayout.emptyStateMaximumHeight
        )
    }
}

private struct MailboxCanvas<Content: View>: View {
    let content: Content
    let maximumWidth: CGFloat

    var body: some View {
        content.frame(
            maxWidth: maximumWidth,
            maxHeight: MailboxCanvasLayout.maximumHeight,
            alignment: .topLeading
        )
        .background(MailboxCanvasLayout.surfaceRole.color)
    }
}

private struct MailboxListCanvas<Content: View>: View {
    let content: Content

    var body: some View {
        content.scrollContentBackground(
            MailboxCanvasLayout.listBackgroundVisibility
        )
        .background(MailboxCanvasLayout.surfaceRole.color)
    }
}

extension View {
    /// A list section header (a date, a card) pinned at the top as the list scrolls. Under the
    /// window's toolbar the list's hard scroll edge reaches down behind a pinned header, which
    /// then read as part of the toolbar, a taller band. The header covers it in the list's
    /// own colour, so the toolbar band ends at the toolbar.
    func mailboxSectionHeaderBackground() -> some View {
        #if os(macOS)
        frame(maxWidth: .infinity, alignment: .leading)
            // Past the header row's own insets, so no strip of the band shows at its sides.
            .background { PlainpostTokens.Palette.canvas.padding(.horizontal, -24) }
        #else
        self
        #endif
    }
}
