import Foundation

/// The conversation as the user sees it, rebuilt from events. Hosts persist it as JSON.
public struct ParleyTranscript: Sendable, Equatable, Codable {
    public private(set) var items: [ParleyItem]
    public private(set) var isResponding: Bool

    /// Keeps on review card `id` only the messages it was approved for.
    public mutating func narrowConfirmation(id: String, to messageIDs: [String]) {
        guard let index = items.lastIndex(where: { $0.id == "confirmation:\(id)" }),
              case .confirmation(var card, let state) = items[index] else { return }
        card.reviewMessageIDs = messageIDs
        items[index] = .confirmation(card, state: state)
    }

    public init(items: [ParleyItem] = [], isResponding: Bool = false) {
        self.items = items
        self.isResponding = isResponding
    }

    public mutating func apply(_ event: ParleyEvent) {
        switch event {
        case let .userMessage(id, text):
            items.append(.user(id: id, text: text))
            isResponding = true
        case let .textDelta(id, text):
            if let index = items.lastIndex(where: { $0.id == id }),
               case let .assistant(_, existing, _) = items[index] {
                items[index] = .assistant(id: id, text: existing + text, isStreaming: true)
            } else {
                items.append(.assistant(id: id, text: text, isStreaming: true))
            }
        case let .toolStarted(call):
            items.append(.tool(call, state: .running))
        case let .toolFinished(id, state):
            guard let index = items.lastIndex(where: { $0.id == "tool:\(id)" }),
                  case let .tool(call, .running) = items[index] else { return }
            items[index] = .tool(call, state: state)
        case let .toolDetail(id, block):
            guard let index = items.lastIndex(where: { $0.id == "tool:\(id)" }),
                  case .tool(var call, let state) = items[index] else { return }
            call.detailBlock = block
            items[index] = .tool(call, state: state)
        case let .confirmationRequested(confirmation):
            items.append(.confirmation(confirmation, state: .pending))
        case let .confirmationResolved(id, approved):
            guard let index = items.lastIndex(where: { $0.id == "confirmation:\(id)" }),
                  case let .confirmation(confirmation, .pending) = items[index] else { return }
            items[index] = .confirmation(confirmation, state: approved ? .approved : .cancelled)
        case let .block(block):
            items.append(.block(block))
        case let .undoOffered(undo):
            items.append(.undo(undo, state: .available))
        case let .undoResolved(id, state):
            guard let index = items.lastIndex(where: { $0.id == "undo:\(id)" }),
                  case let .undo(undo, .available) = items[index] else { return }
            items[index] = .undo(undo, state: state)
        case let .scopeChanged(id, title):
            items.append(.scopeDivider(id: id, title: title))
        case .turnFinished:
            finishTurn()
        case let .failed(error):
            finishTurn()
            items.append(.error(error))
        }
    }

    /// Puts `text` in place of the assistant text `id`, e.g. once the host has turned part of
    /// a finished reply into something else. Nothing happens for an ID that isn't assistant text.
    public mutating func replaceAssistantText(id: String, with text: String) {
        guard let index = items.lastIndex(where: { $0.id == id }),
              case let .assistant(_, _, isStreaming) = items[index] else { return }
        items[index] = .assistant(id: id, text: text, isStreaming: isStreaming)
    }

    private mutating func finishTurn() {
        isResponding = false
        items = items.map { item in
            switch item {
            case let .assistant(id, text, true): .assistant(id: id, text: text, isStreaming: false)
            case let .tool(call, .running): .tool(call, state: .cancelled(message: "Stopped"))
            case let .confirmation(confirmation, .pending): .confirmation(confirmation, state: .cancelled)
            default: item
            }
        }
    }
}

public extension ParleyTranscript {
    /// The reply `itemID` belongs to, as the user reads it: every assistant text from the
    /// question before it to the next question, in order, joined by blank lines. Steps, cards
    /// and host blocks are left out. Empty when there is no such item.
    func replyText(containing itemID: String) -> String {
        guard let index = items.firstIndex(where: { $0.id == itemID }) else { return "" }
        func isQuestion(_ item: ParleyItem) -> Bool { if case .user = item { true } else { false } }
        let start = items[..<index].lastIndex(where: isQuestion).map { $0 + 1 } ?? items.startIndex
        let end = items[index...].firstIndex(where: isQuestion) ?? items.endIndex
        return items[start..<end].compactMap { item -> String? in
            guard case let .assistant(_, text, _) = item else { return nil }
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }.joined(separator: "\n\n")
    }

    /// Whether a turn is working with nothing to read yet: it runs, and the last item is not
    /// reply text coming in. A step started after some text, a shown list or an undo offer
    /// counts as working again; a pending confirmation waits for the user, and an error ends it.
    var isWaitingForText: Bool {
        guard isResponding, let last = items.last else { return false }
        switch last {
        case let .assistant(_, text, isStreaming):
            return !isStreaming || text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        case .confirmation(_, .pending), .error: return false
        default: return true
        }
    }

    /// Whether the running turn is waiting for the user to answer a card. The user may write
    /// meanwhile: the host decides what a message sent then does to the waiting card.
    var isAwaitingConfirmation: Bool {
        isResponding && items.contains { if case .confirmation(_, .pending) = $0 { true } else { false } }
    }

    /// Where Copy sits: the last finished reply's last text. Nil while a reply is coming, or
    /// when the last question got no text.
    var lastReplyItemID: String? {
        guard !isResponding else { return nil }
        for item in items.reversed() {
            switch item {
            case .user: return nil
            case let .assistant(id, text, _) where !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty: return id
            default: continue
            }
        }
        return nil
    }
}
