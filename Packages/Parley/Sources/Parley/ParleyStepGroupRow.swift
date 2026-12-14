import ParleyCore
import SwiftUI

/// One tool step of a run, as the transcript has it.
struct ParleyStep: Equatable {
    var call: ParleyToolCall
    var state: ParleyToolState
}

/// A row of the chat: one item, or a run of consecutive tool steps folded under one line.
enum ParleyChatRow: Equatable, Identifiable {
    case item(ParleyItem)
    case steps([ParleyStep])

    /// A run keeps its first step's ID, so it is the same row as it grows.
    var id: String { lead.id }

    /// The item that stands for the row when spacing it: a run spaces as its first step.
    var lead: ParleyItem {
        switch self {
        case let .item(item): item
        case let .steps(steps): .tool(steps[0].call, state: steps[0].state)
        }
    }

    /// The rows for `items`: consecutive steps fold into one run, or take no row at all
    /// without step rows.
    static func rows(_ items: [ParleyItem], showsToolSteps: Bool) -> [ParleyChatRow] {
        var rows: [ParleyChatRow] = []
        for item in items {
            guard case let .tool(call, state) = item else { rows.append(.item(item)); continue }
            guard showsToolSteps else { continue }
            if case var .steps(steps) = rows.last {
                steps.append(ParleyStep(call: call, state: state))
                rows[rows.count - 1] = .steps(steps)
            } else {
                rows.append(.steps([ParleyStep(call: call, state: state)]))
            }
        }
        return rows
    }
}

/// A run of tool steps as one quiet line, the way Superhuman's Ask AI shows its work: while
/// the turn works on it, it shimmers with the running step ("Searching mail…") or "Thinking…"
/// between steps; once text follows, it settles to what was done. Tap to see each step.
struct ParleyStepGroupRow: View {
    let steps: [ParleyStep]
    /// Whether the turn is still working on this run: it is the last row and no text follows.
    let isActive: Bool
    let thinkingLabel: String
    let renderBlock: ((ParleyBlock) -> AnyView)?
    @State private var isExpanded = false

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Button { withAnimation(.snappy(duration: 0.2)) { isExpanded.toggle() } } label: {
                HStack(spacing: 6) {
                    Text(Self.line(steps, isActive: isActive, thinkingLabel: thinkingLabel))
                        .lineLimit(1).truncationMode(.tail)
                        .parleyShimmer(isActive)
                    Image(systemName: "chevron.right")
                        .font(.caption2.weight(.semibold))
                        .rotationEffect(.degrees(isExpanded ? 90 : 0))
                        .foregroundStyle(.tertiary)
                }
                .foregroundStyle(ParleyStyle.quietText)
                .padding(.vertical, 3)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityElement(children: .combine)
            .accessibilityHint(Text(isExpanded ? "Hides steps" : "Shows steps"))
            .accessibilityIdentifier("parley.steps")

            if isExpanded {
                VStack(alignment: .leading, spacing: ParleyStyle.toolStepSpacing) {
                    ForEach(steps, id: \.call.id) { step in
                        ParleyToolRow(call: step.call, state: step.state, renderBlock: renderBlock)
                    }
                }
                .padding(.leading, 12)
            }
        }
    }

    /// What the line says: the running step, "Thinking…" between steps, then a settled
    /// summary. A single step settles to its own line, e.g. "Searched mail · 12 results".
    static func line(_ steps: [ParleyStep], isActive: Bool, thinkingLabel: String) -> String {
        if let running = steps.last(where: { if case .running = $0.state { true } else { false } }) {
            return running.call.title.hasSuffix("…") ? running.call.title : running.call.title + "…"
        }
        if isActive { return thinkingLabel }
        if steps.count == 1 { return ParleyToolRow.line(steps[0].call, steps[0].state) }
        let count = "\(steps.count) steps"
        if steps.contains(where: { if case .cancelled = $0.state { true } else { false } }) { return "Stopped · \(count)" }
        let failed = steps.filter { if case .failed = $0.state { true } else { false } }.count
        return failed > 0 ? "Done thinking · \(count), \(failed) failed" : "Done thinking · \(count)"
    }
}

extension View {
    /// A light band sweeping across while `isActive`, as on a line that is still working.
    /// Still with Reduce Motion.
    public func parleyShimmer(_ isActive: Bool) -> some View { modifier(ParleyShimmer(isActive: isActive)) }
}

struct ParleyShimmer: ViewModifier {
    let isActive: Bool
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    static let period: TimeInterval = 1.6

    func body(content: Content) -> some View {
        if isActive && !reduceMotion {
            content.overlay {
                TimelineView(.animation(minimumInterval: 1.0 / 30)) { context in
                    let progress = context.date.timeIntervalSinceReferenceDate.truncatingRemainder(dividingBy: Self.period) / Self.period
                    // The band's centre runs from just before the leading edge to just past the trailing one.
                    let centre = -0.3 + 1.6 * progress
                    content
                        .foregroundStyle(.primary)
                        .mask {
                            LinearGradient(colors: [.clear, .black, .clear],
                                           startPoint: UnitPoint(x: centre - 0.3, y: 0.5),
                                           endPoint: UnitPoint(x: centre + 0.3, y: 0.5))
                        }
                }
                .allowsHitTesting(false)
                .accessibilityHidden(true)
            }
        } else {
            content
        }
    }
}
