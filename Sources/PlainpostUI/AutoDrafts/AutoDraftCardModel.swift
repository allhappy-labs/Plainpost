import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import SwiftUI

/// The card under a conversation's last message: that message's Auto Draft, if it has one. The
/// text is shown and handed to the composer as the model wrote it.
@MainActor
public final class AutoDraftCardModel: ObservableObject {
    @Published public private(set) var draft: AutoDraft?
    @Published public var selectedIndex = 0

    private let store: SQLiteMailStore
    private var messageID: MessageID?
    private var subscription: AnyCancellable?

    public init(store: SQLiteMailStore, center: NotificationCenter = .default) {
        self.store = store
        subscription = center.publisher(for: MailStoreChangeSignal.notificationName)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in MainActor.assumeIsolated { self?.reload() } }
    }

    /// The conversation on screen changed: its last message, or nil with none open.
    public func show(messageID: String?) {
        let next = messageID.map { MessageID($0) }
        guard next != self.messageID else { return }
        self.messageID = next
        selectedIndex = 0
        reload()
    }

    /// A screen leaving: clears the card only while it still shows that screen's message, so the
    /// conversation it uncovers keeps its own.
    public func hide(ifShowing messageID: String?) {
        guard let messageID, self.messageID == MessageID(messageID) else { return }
        show(messageID: nil)
    }

    public func reload() {
        let next = messageID.flatMap { (try? store.autoDraft(messageID: $0)) ?? nil }
        guard next != draft else { return }
        draft = next
        if selectedIndex >= (next?.replies.count ?? 0) { selectedIndex = 0 }
    }

    /// Where the card goes: under the last message, only with no reply open or parked there.
    nonisolated static func showsCard(draftMessageID: String?, lastMessageID: String?, composerOpen: Bool, hasParkedDraft: Bool) -> Bool {
        !composerOpen && !hasParkedDraft && draftMessageID != nil && draftMessageID == lastMessageID
    }

    /// The alternatives show as chips only when there is a choice: one reply is just the text.
    nonisolated static func showsChips(replyCount: Int) -> Bool { replyCount > 1 }

    /// The text's room in the card, about six lines; a longer draft scrolls inside it.
    nonisolated static let bodyMaxHeight: CGFloat = 132

    public var selectedBody: String? {
        guard let draft, draft.replies.indices.contains(selectedIndex) else { return nil }
        return draft.replies[selectedIndex].body
    }

    public func select(_ index: Int) {
        guard draft?.replies.indices.contains(index) == true else { return }
        selectedIndex = index
    }

    /// ←/→ between the chips; stops at either end.
    public func moveSelection(by offset: Int) {
        select(selectedIndex + offset)
    }

    public var providerCaption: String {
        // The draft records who wrote it, so a later switch of vendor doesn't rename it.
        draft.flatMap { AIProviderSelection.remoteVendor($0.providerID) }.map { "by \($0.displayName)" } ?? "by Apple Intelligence"
    }

    /// Opens the composer with the selected reply. Once it opened, it has the text, so the draft
    /// is used up; if it didn't, the card stays.
    public func edit(open: (String) async -> Bool) async throws {
        guard let draft, let body = selectedBody else { return }
        guard await open(body) else { return }
        try store.consumeAutoDraft(messageID: draft.messageID)
        reload()
    }

    public func discard() throws {
        guard let draft else { return }
        try store.dismissAutoDraft(messageID: draft.messageID, now: Date())
        reload()
    }
}

/// How a card shows the model's text.
enum AutoDraftText {
    /// The model's Markdown; text that doesn't parse shows as it is.
    static func rendered(_ markdown: String) -> AttributedString {
        (try? AttributedString(
            markdown: markdown, options: .init(interpretedSyntax: .inlineOnlyPreservingWhitespace)
        )) ?? AttributedString(markdown)
    }
}

/// Which rows say "Auto Draft".
@MainActor
public final class AutoDraftMarkers: ObservableObject {
    @Published public private(set) var keys: Set<String> = []

    private let load: @Sendable () -> Set<String>
    private var subscription: AnyCancellable?

    public init(load: @escaping @Sendable () -> Set<String>, center: NotificationCenter = .default) {
        self.load = load
        subscription = center.publisher(for: MailStoreChangeSignal.notificationName)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in MainActor.assumeIsolated { self?.reload() } }
        reload()
    }

    public func reload() {
        Task { [weak self, load] in
            let next = await Task.detached { load() }.value
            guard let self, next != self.keys else { return }
            self.keys = next
        }
    }
}

extension EnvironmentValues {
    @Entry var mailAutoDraftKeys: Set<String> = []
}

struct AutoDraftKeysModifier: ViewModifier {
    @ObservedObject var markers: AutoDraftMarkers

    func body(content: Content) -> some View {
        content.environment(\.mailAutoDraftKeys, markers.keys)
    }
}
