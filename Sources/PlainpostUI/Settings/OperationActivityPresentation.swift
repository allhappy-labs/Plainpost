import Foundation
import PlainpostOperations
import SwiftUI

/// Readable metadata for one activity row: what stage it's in, which account, and
/// (for finished rows) when it ended. Never surfaces provider/model internals, attempt
/// counters, or the job id.
enum OperationActivityPresentation {
    static func metadata(_ row: OperationActivityRowModel, now: Date) -> String {
        var parts = [row.phase]
        if !row.isActive, let ended = row.terminalOccurrenceAt {
            parts.append(RelativeDateTimeFormatter().localizedString(for: ended, relativeTo: now))
        }
        return parts.joined(separator: " · ")
    }

    /// The row's second line: the metadata, then a running job's progress ("42 of 100 · 42%").
    static func subtitle(_ row: OperationActivityRowModel, now: Date) -> String {
        let metadata = metadata(row, now: now)
        guard let progress = progress(row) else { return metadata }
        return metadata.isEmpty ? progress : "\(metadata) · \(progress)"
    }

    /// "42 of 100 · 42%" while an active job knows its total; nil otherwise.
    static func progress(_ row: OperationActivityRowModel) -> String? {
        guard row.isActive, let fraction = row.progressFraction else { return nil }
        return "\(row.current.formatted()) of \((row.total ?? 0).formatted()) · \(Int(fraction * 100))%"
    }

    /// The status at the row's trailing edge: a spinner while it runs, a warning when it's
    /// paused, failed or partly failed, a check when it completed.
    static func statusKind(_ row: OperationActivityRowModel) -> FormStatusKind {
        if row.isPartialFailure { return .attention }
        return switch row.state {
        case .queued, .running: .working
        case .paused, .failed, .deliveryUncertain: .attention
        case .completed: .ok
        case .cancelled: .note
        }
    }

    /// A bar under a running (not paused) job whose total is known.
    static func showsProgressBar(_ row: OperationActivityRowModel) -> Bool {
        row.isActive && row.state != .paused && row.progressFraction != nil
    }

    /// The result's line under the row: a warning for a failure, else a note.
    static func resultKind(_ row: OperationActivityRowModel) -> FormStatusKind {
        row.state == .failed || row.isPartialFailure ? .attention : .note
    }
}

/// One job in Settings › Advanced › Activity and Recent Events, on the kit: its title and stage
/// (and progress), its status trailing, a progress bar while it runs, and its result.
struct OperationActivityFormRow: View {
    let operation: OperationActivityRowModel

    var body: some View {
        if operation.isActive {
            TimelineView(.periodic(from: .now, by: 1)) { context in
                content(now: context.date)
            }
        } else {
            content(now: operation.updatedAt)
        }
    }

    private func content(now: Date) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            FormRow(operation.title, subtitle: OperationActivityPresentation.subtitle(operation, now: now)) {
                FormStatus(OperationActivityPresentation.statusKind(operation), operation.statusLabel)
            }
            if OperationActivityPresentation.showsProgressBar(operation), let fraction = operation.progressFraction {
                ProgressView(value: fraction)
                    .accessibilityHidden(true)
            }
            if let result = operation.resultDetail {
                FormStatus(OperationActivityPresentation.resultKind(operation), result)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("DiagnosticsOperationRow-\(operation.id)")
    }
}
