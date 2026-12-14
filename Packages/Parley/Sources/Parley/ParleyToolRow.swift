import SwiftUI

/// One quiet line per tool step: its icon and what it is doing or did. Tap to see what it was
/// asked and what came back, as readable lines rather than raw JSON, and the step's host
/// block (e.g. the messages it read) when it has one and `renderBlock` is given.
public struct ParleyToolRow: View {
    let call: ParleyToolCall
    let state: ParleyToolState
    let renderBlock: ((ParleyBlock) -> AnyView)?
    @State private var isExpanded = false

    public init(call: ParleyToolCall, state: ParleyToolState, renderBlock: ((ParleyBlock) -> AnyView)? = nil) {
        self.call = call; self.state = state; self.renderBlock = renderBlock
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Button { withAnimation(.snappy(duration: 0.2)) { isExpanded.toggle() } } label: {
                HStack(spacing: 8) {
                    Image(systemName: call.systemImage ?? "gearshape")
                        .symbolRenderingMode(.hierarchical)
                        .foregroundStyle(iconStyle)
                        .frame(width: 18)
                    Text(Self.line(call, state)).lineLimit(1).truncationMode(.tail)
                    if case .running = state { ProgressView().controlSize(.mini) }
                    Image(systemName: "chevron.right")
                        .font(.caption2.weight(.semibold))
                        .rotationEffect(.degrees(isExpanded ? 90 : 0))
                        .foregroundStyle(.tertiary)
                }
                .font(ParleyStyle.rowFont)
                .foregroundStyle(ParleyStyle.quietText)
                .padding(.vertical, 3)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityElement(children: .combine)
            .accessibilityHint(Text(isExpanded ? "Hides details" : "Shows details"))

            if isExpanded { ParleyToolDetails(call: call, state: state, renderBlock: renderBlock).padding(.leading, 26) }
        }
    }

    private var iconStyle: Color {
        if case .failed = state { return .orange }
        return ParleyStyle.quietText
    }

    /// What the row says: the running title, the done title with the summary, a short human
    /// failure line (the technical reason is in the details), or why it stopped.
    static func line(_ call: ParleyToolCall, _ state: ParleyToolState) -> String {
        switch state {
        case .running: call.title
        case let .succeeded(summary, _):
            summary.isEmpty ? (call.doneTitle ?? call.title) : "\(call.doneTitle ?? call.title) · \(summary)"
        case .failed: call.failedTitle ?? "\(call.title) failed"
        case let .cancelled(message): "\(call.title) · \(message)"
        }
    }

    /// One labelled line of a step's details.
    struct DetailLine: Equatable, Hashable {
        var label: String
        var value: String
        /// Short machine values (IDs, numbers) set in monospace.
        var isCode: Bool
    }

    static let valueLimit = 80
    static let listedItemLimit = 6
    static let itemLimit = 24

    /// The arguments as labelled lines, sorted by name: a list of IDs reads as a count and its
    /// first few IDs, strings read plainly, and long values are cut short. `omittingIDs` leaves
    /// out the `_id` and `_ids` arguments, for details whose block shows what they name.
    static func argumentLines(_ json: String, omittingIDs: Bool = false) -> [DetailLine] {
        guard let data = json.data(using: .utf8),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return [DetailLine(label: "Arguments", value: truncated(json, valueLimit), isCode: true)]
        }
        let keys = object.keys.sorted().filter { !omittingIDs || !($0.hasSuffix("_id") || $0.hasSuffix("_ids")) }
        return keys.map { key in
            let isIDKey = key.hasSuffix("_id")
            switch object[key] {
            case let text as String:
                return DetailLine(label: label(for: key), value: truncated(text, valueLimit), isCode: isIDKey)
            case let number as NSNumber:
                let isBool = CFGetTypeID(number) == CFBooleanGetTypeID()
                return DetailLine(label: label(for: key), value: isBool ? (number.boolValue ? "true" : "false") : number.stringValue, isCode: true)
            case is NSNull, nil:
                return DetailLine(label: label(for: key), value: "none", isCode: true)
            case let items as [Any] where items.allSatisfy({ $0 is String }):
                let strings = items.compactMap { $0 as? String }
                let noun = key.hasSuffix("_ids") ? String(key.dropLast(4)) : "item"
                var listed = strings.prefix(listedItemLimit).map { truncated($0, itemLimit) }
                if strings.count > listedItemLimit { listed.append("…") }
                let count = strings.count == 1 ? "1 \(noun)" : "\(strings.count) \(noun)s"
                return DetailLine(label: label(for: key), value: strings.isEmpty ? "none" : "\(count): \(listed.joined(separator: ", "))", isCode: false)
            case let other?:
                let data = try? JSONSerialization.data(withJSONObject: other, options: [.fragmentsAllowed, .sortedKeys, .withoutEscapingSlashes])
                return DetailLine(label: label(for: key), value: truncated(data.map { String(decoding: $0, as: UTF8.self) } ?? "\(other)", valueLimit), isCode: true)
            }
        }
    }

    /// What came back: the success detail, or the technical reason a step failed or stopped.
    static func resultLine(_ state: ParleyToolState) -> DetailLine? {
        switch state {
        case .running: nil
        case let .succeeded(_, detail): detail.isEmpty ? nil : DetailLine(label: "Result", value: detail, isCode: false)
        case let .failed(message): DetailLine(label: "Error", value: message, isCode: false)
        case let .cancelled(message): DetailLine(label: "Result", value: message, isCode: false)
        }
    }

    /// "message_ids" → "Messages", "draft_id" → "Draft", "start_date" → "Start date".
    static func label(for key: String) -> String {
        var name = key
        if name.hasSuffix("_ids") { name = String(name.dropLast(4)) + "s" } else if name.hasSuffix("_id") { name = String(name.dropLast(3)) }
        name = name.replacingOccurrences(of: "_", with: " ")
        return name.prefix(1).uppercased() + name.dropFirst()
    }

    static func truncated(_ text: String, _ limit: Int) -> String {
        text.count > limit ? String(text.prefix(limit)) + "…" : text
    }
}

/// Where a host block is shown, so a renderer can fit it: a step's details and a confirmation
/// already sit on a card, so a block there goes without its own.
public enum ParleyBlockPlacement: Sendable, Equatable {
    case transcript
    case toolDetails
    /// A confirmation card's `detailBlock`, with the card as it stands: its ID for the host's
    /// review, and, once answered, the messages it was approved for.
    case confirmation(ParleyConfirmation, state: ParleyConfirmationState)
}

public extension EnvironmentValues {
    @Entry var parleyBlockPlacement: ParleyBlockPlacement = .transcript
}

/// A tool step's details: what it was asked, as labelled lines, and what came back. A step with
/// a host block shows it under the lines in place of the ID arguments it covers.
struct ParleyToolDetails: View {
    let call: ParleyToolCall
    let state: ParleyToolState
    var renderBlock: ((ParleyBlock) -> AnyView)? = nil

    /// The host block to show, when the step has one and there is a renderer for it.
    private var shownBlock: ParleyBlock? { renderBlock == nil ? nil : call.detailBlock }

    var body: some View {
        let block = shownBlock
        let lines = ParleyToolRow.argumentLines(call.argumentsJSON, omittingIDs: block != nil)
            + [ParleyToolRow.resultLine(state)].compactMap { $0 }
        VStack(alignment: .leading, spacing: 8) {
            if !lines.isEmpty || block == nil {
                Grid(alignment: .leadingFirstTextBaseline, horizontalSpacing: 10, verticalSpacing: 4) {
                    if lines.isEmpty {
                        GridRow { Text("No arguments").foregroundStyle(ParleyStyle.quietText) }
                    }
                    ForEach(lines, id: \.self) { line in
                        GridRow {
                            Text(line.label).foregroundStyle(ParleyStyle.quietText)
                            Text(line.value)
                                .font(line.isCode ? ParleyStyle.monoFont : .caption)
                                .foregroundStyle(.primary)
                                .textSelection(.enabled)
                        }
                    }
                }
            }
            if let block, let renderBlock {
                renderBlock(block).environment(\.parleyBlockPlacement, .toolDetails)
            }
        }
        .font(.caption)
        .padding(10)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(ParleyStyle.cardFill, in: .rect(cornerRadius: 10))
    }
}
