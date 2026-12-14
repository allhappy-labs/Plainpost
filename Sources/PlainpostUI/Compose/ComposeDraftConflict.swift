import SwiftUI
import PlainpostCore

/// A draft save the core refused by its revision (#37), as compose shows it on both apps: what happened and the
/// choices. One model for the Mac and the iPhone; `ComposeStatusRows` draws it with `ComposeDraftConflictRow`.
public struct ComposeDraftConflict: Equatable, Sendable {
    /// What the person can do about it.
    public enum Choice: Hashable, Sendable {
        /// Save this version over the other one (the draft's base moves to the conflict's revision).
        case keepMine
        /// Keep this version as a separate draft; the other stays as it is.
        case keepBoth
    }

    public let conflict: DraftRevisionConflict

    public init(_ conflict: DraftRevisionConflict) {
        self.conflict = conflict
    }

    /// The copy gone from the server (sent, discarded or taken over elsewhere), not merely changed.
    public var draftIsGone: Bool { conflict.location != .local && conflict.current == 0 }

    public var title: String {
        if conflict.location == .local { return "This draft changed in another window." }
        if !draftIsGone { return "This draft changed on another device." }
        return conflict.location == .server
            ? "This draft is no longer in your Drafts folder."
            : "This draft is no longer saved on your server."
    }

    public var message: String {
        if conflict.location == .local {
            return "Keep yours as a separate draft, or close this one and open it again to see the latest."
        }
        return draftIsGone
            ? "It may have been sent or deleted elsewhere. Keep your version to save it again, or keep it as a new draft."
            : "Keep your version to replace the other one, or keep both as separate drafts."
    }

    /// Keep mine needs the composer's handler to save over the other version; a local conflict has nothing to keep
    /// it over (reopen instead).
    public func choices(canKeepMine: Bool) -> [Choice] {
        conflict.location != .local && canKeepMine ? [.keepMine, .keepBoth] : [.keepBoth]
    }

    public static func title(of choice: Choice) -> String {
        switch choice {
        case .keepMine: "Keep My Version"
        case .keepBoth: "Keep Both"
        }
    }

    static func accessibilityIdentifier(of choice: Choice) -> String {
        switch choice {
        case .keepMine: "compose.draftConflict.keepMine"
        case .keepBoth: "compose.draftConflict.keepBoth"
        }
    }
}

/// The composer's handler can save its version over another (keep mine): the core-backed handlers, which save
/// through `PlainpostCore.keepMyDraftVersion`. A handler without it offers keep both only.
public protocol ComposerDraftConflictResolving: Sendable {
    /// Saves `input` as the draft `draftID` over the version at `current`, so its next server save replaces that
    /// version (and only that one).
    func keepMyVersion(input: ComposerDraftInput, draftID: String, over current: Int64) async throws -> Draft
}

/// The conflict in compose's status rows, on both apps: the title and message, and a button per choice.
struct ComposeDraftConflictRow: View {
    @Bindable var composer: ComposerViewModel
    let conflict: ComposeDraftConflict

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            StatusMessage(.warning, conflict.title, showsGlyph: true, size: .compact)
            Text(conflict.message)
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .fixedSize(horizontal: false, vertical: true)
            // Side by side on the Mac while every choice fits whole; on an iPhone one under another,
            // full width, in the same order (all in one slot, so no layout reorders them).
            ActionButtonRow(spacing: PlainpostTokens.Spacing.m, spreads: false) {
                EmptyView()
            } primary: {
                ForEach(conflict.choices(canKeepMine: composer.canKeepMyDraftVersion), id: \.self) { choice in
                    Button(ComposeDraftConflict.title(of: choice)) {
                        Task { await composer.resolveDraftConflict(choice) }
                    }
                    #if os(iOS)
                    .buttonStyle(.plainpost(.secondary, size: .small))
                    #else
                    .buttonStyle(.borderless)
                    .font(PlainpostTokens.Typography.footnote.weight(.semibold))
                    #endif
                    .disabled(composer.isWorking)
                    .accessibilityIdentifier(ComposeDraftConflict.accessibilityIdentifier(of: choice))
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("compose.draftConflict")
    }
}
