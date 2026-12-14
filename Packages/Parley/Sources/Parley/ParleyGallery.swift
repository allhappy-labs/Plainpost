import SwiftUI

/// Every component state from the approved mockups, for previews and design snapshots.
public struct ParleyGallery: View {
    public init() {}

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 20) {
                section("Suggestions with a primary one") {
                    ParleySuggestionChips(suggestions: [
                        ParleySuggestion(id: "sum", title: "Summarize this thread", systemImage: "sparkles", isPrimary: true),
                        ParleySuggestion(id: "tr", title: "Translate to English", systemImage: "character.bubble"),
                        ParleySuggestion(id: "dr", title: "Draft an answer", systemImage: "square.and.pencil"),
                        ParleySuggestion(id: "ask", title: "What do they want from me?", systemImage: "questionmark.bubble"),
                    ]) { _ in }
                }
                section("Suggestions centred under an empty state") {
                    ParleySuggestionChips(suggestions: [
                        ParleySuggestion(id: "new", title: "What's new today?", systemImage: "envelope.badge"),
                        ParleySuggestion(id: "due", title: "What is due?", systemImage: "calendar"),
                        ParleySuggestion(id: "week", title: "Summarize this week"),
                    ], alignment: .center) { _ in }
                    .frame(maxWidth: .infinity)
                }
                section("Working") {
                    ParleyUserBubble(text: "Which open tasks are due this week?")
                    ParleyToolRow(call: Self.call("list", "Listing tasks", done: "Listed tasks", image: "checklist"),
                                  state: .succeeded(summary: "24 items", detail: ""))
                    ParleyToolRow(call: Self.call("read", "Reading 5 notes", image: "doc.text"), state: .running)
                    ParleyAssistantText(text: "Three are due. The most urgent is the **venue deposit**", isStreaming: true)
                }
                section("Tool details, failure and stop") {
                    ParleyToolRow(call: Self.call("search", "Searching", done: "Searched", image: "magnifyingglass",
                                                  json: #"{"from":"slack.com","after":"2026-10-05"}"#),
                                  state: .succeeded(summary: "6 results", detail: "→ 6 items"))
                    ParleyToolDetails(call: Self.call("show", "Showing", image: "list.bullet.rectangle",
                                                      json: #"{"message_ids":["m1","m2","m3","m4","m5","m6","m7"],"title":"Orders"}"#),
                                      state: .failed(message: "These IDs did not come from an earlier tool result: m9"))
                    ParleyToolRow(call: Self.call("move", "Moving", failed: "Couldn't move", image: "folder"),
                                  state: .failed(message: "1 of 6 failed · offline"))
                    ParleyToolRow(call: Self.call("send", "Sending", image: "paperplane"), state: .cancelled(message: "Cancelled"))
                }
                section("Errors") {
                    ParleyErrorCard(error: ParleyError(id: "e1", title: "The provider rejected the API key", detail: "401 · Check the key.",
                                                       actions: [ParleyAction(id: "settings", title: "Open settings"), ParleyAction(id: "retry", title: "Retry")])) { _ in }
                }
                section("Confirmation and undo") {
                    ParleyConfirmationCard(confirmation: ParleyConfirmation(id: "c", title: "Delete 6 items?", detail: "They can be restored later.",
                                                                            approveTitle: "Delete", cancelTitle: "Cancel", isDestructive: true),
                                           state: .pending) { _ in }
                    ParleyUndoBar(undo: ParleyUndo(id: "u", label: "Moved 6", expiresAt: .distantFuture), state: .available) {}
                }
                section("Composer") {
                    ParleyComposer(text: .constant(""), placeholder: "Ask anything…",
                                   scope: ParleyScope(id: "s", title: "This conversation", systemImage: "doc.text"), scopeMenu: [],
                                   isResponding: false, isEnabled: true, onSend: { _ in }, onStop: {}, onSelectScope: { _ in })
                    ParleyComposer(text: .constant("Ready to send"), placeholder: "Ask anything…", scope: nil, scopeMenu: [],
                                   isResponding: false, isEnabled: true, onSend: { _ in }, onStop: {}, onSelectScope: { _ in })
                    ParleyComposer(text: .constant("Stop me"), placeholder: "Ask anything…", scope: nil,
                                   scopeMenu: [ParleyScope(id: "all", title: "Everything", systemImage: "tray")],
                                   isResponding: true, isEnabled: true, onSend: { _ in }, onStop: {}, onSelectScope: { _ in })
                }
            }
            .padding(16)
        }
    }

    private static func call(_ name: String, _ title: String, done: String? = nil, failed: String? = nil,
                             image: String, json: String = "{}") -> ParleyToolCall {
        ParleyToolCall(id: name, name: name, title: title, argumentsJSON: json, systemImage: image, doneTitle: done, failedTitle: failed)
    }

    @ViewBuilder private func section<Content: View>(_ title: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: 10) {
            Text(title).font(.caption).textCase(.uppercase).foregroundStyle(.secondary)
            content()
        }
    }
}

#Preview("Parley gallery") { ParleyGallery().frame(width: 420, height: 1_200) }
