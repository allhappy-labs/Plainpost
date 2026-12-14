import SwiftUI

/// The row under a list's last row about its older mail (scroll past the window), the same view in the iPhone's
/// lists and the Mac's mail list. A loading or failed row that shows asks for older mail (`load(false)`, a scroll:
/// the list's model decides whether to call); Load Older Mail and Try Again ask with force (`load(true)`).
/// A footer still on screen after a load asks again once its `trigger` changes (the list's rows before any filter, or
/// a call ended), or once its state does (back online).
struct OlderMailFooterView: View {
    let footer: OlderMailFooter
    let trigger: OlderMailFooterTrigger
    let load: (_ force: Bool) -> Void

    private struct Trigger: Hashable {
        let footer: OlderMailFooter
        let list: OlderMailFooterTrigger
    }

    var body: some View {
        content
            .frame(maxWidth: .infinity)
            .padding(.vertical, PlainpostTokens.Spacing.s)
            .task(id: Trigger(footer: footer, list: trigger)) {
                guard footer == .loading || footer == .failed else { return }
                load(false)
            }
            .accessibilityIdentifier("mailbox.older-mail")
    }

    @ViewBuilder
    private var content: some View {
        switch footer {
        case .loading:
            LoadingRow(OlderMailFooter.loadingText)
        case .loadMore:
            Button(OlderMailFooter.loadMoreTitle) { load(true) }
                .buttonStyle(.plainpost(.secondary, size: .small))
                .accessibilityIdentifier("mailbox.older-mail.load")
        case .failed:
            ViewThatFits(in: .horizontal) {
                HStack(spacing: PlainpostTokens.Spacing.s) { failedText; tryAgain }
                VStack(spacing: PlainpostTokens.Spacing.xs) { failedText; tryAgain }
            }
        case .offline:
            Text(OlderMailFooter.offlineText)
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .multilineTextAlignment(.center)
        }
    }

    private var failedText: some View {
        Text(OlderMailFooter.failedText)
            .font(PlainpostTokens.Typography.callout)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
    }

    private var tryAgain: some View {
        Button(OlderMailFooter.tryAgainTitle) { load(true) }
            .buttonStyle(.plainpost(.secondary, size: .small))
            .accessibilityIdentifier("mailbox.older-mail.try-again")
    }
}
