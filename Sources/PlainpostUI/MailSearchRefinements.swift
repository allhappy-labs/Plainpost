import SwiftUI
import PlainpostCore
import PlainpostProtocolTypes

/// The search a refinement leads to: the query and scope the core worked out (`SearchRefinements`), which the
/// shell sets and submits.
struct MailSearchRefinementApplication: Equatable {
    let query: String
    let scope: MailSearchSelectionScope
}

/// A quiet chip above the results: "Search all mail", or a filter the query doesn't have yet
/// (From, Has attachment, Date, Account). A chip with options opens a menu.
struct MailSearchRefinement: Equatable, Identifiable {
    enum Kind: String, Equatable {
        case searchAllMail, from, hasAttachment, date, account
    }

    struct Option: Equatable, Identifiable {
        let title: String
        let application: MailSearchRefinementApplication
        var id: String { title + "\u{1F}" + application.query + "\u{1F}" + application.scope.accountIDs.map(\.rawValue).joined(separator: ",") }
    }

    let kind: Kind
    let title: String
    let systemImage: String
    /// The chip's own action; nil when it opens `options` instead.
    let application: MailSearchRefinementApplication?
    let options: [Option]

    var id: String { kind.rawValue }
}

/// Which refinements a result list offers and the search each leads to: the core's (`SearchRefinements`, in
/// `core/policy/searchquery`), on both apps. Only the glyphs are the shell's.
enum MailSearchRefinements {
    /// How many loaded rows' senders go to the core (it offers the first few distinct ones).
    static let maxSendersSent = 200

    static func refinements(
        query: String,
        scope: MailSearchSelectionScope,
        accounts: [MailSearchAccount],
        rows: [MailSearchHit],
        parser: any MailSearchQueryParsing
    ) -> [MailSearchRefinement] {
        guard !rows.isEmpty else { return [] }
        let senders = rows.prefix(maxSendersSent).map { hit in
            let row = MailSearchResultRowPresentation.make(hit)
            return CoreAPIV1.SearchRefinementSender(name: row.senderName, address: row.senderAddress)
        }
        let refinementAccounts: [CoreAPIV1.SearchRefinementAccount] = accounts.map {
            CoreAPIV1.SearchRefinementAccount(accountID: $0.id.rawValue, displayName: $0.displayName)
        }
        let chips = parser.refinements(
            query: query, scope: scope, hasResults: true, accounts: refinementAccounts, senders: Array(senders)
        )
        return chips.compactMap { Self.refinement($0) }
    }

    /// The core's chip as the row shows it; nil for a kind this build doesn't know.
    static func refinement(_ chip: CoreAPIV1.SearchRefinement) -> MailSearchRefinement? {
        guard let kind = MailSearchRefinement.Kind(rawValue: chip.refinementKind.rawValue) else { return nil }
        let own: MailSearchRefinementApplication? = chip.target.map { Self.application($0) }
        let options: [MailSearchRefinement.Option] = chip.options.map { option in
            MailSearchRefinement.Option(title: option.title, application: Self.application(option.target))
        }
        return MailSearchRefinement(kind: kind, title: chip.title, systemImage: systemImage(kind), application: own, options: options)
    }

    static func application(_ target: CoreAPIV1.SearchRefinementTarget) -> MailSearchRefinementApplication {
        let accountIDs: [AccountID] = target.scope.accountIDs.map { AccountID($0) }
        let mailboxIDs: [MailboxID] = target.scope.mailboxIDs.map { MailboxID($0) }
        return MailSearchRefinementApplication(
            query: target.query, scope: MailSearchSelectionScope(accountIDs: accountIDs, mailboxIDs: mailboxIDs)
        )
    }

    static func systemImage(_ kind: MailSearchRefinement.Kind) -> String {
        switch kind {
        case .searchAllMail: "tray.2"
        case .from: "person"
        case .hasAttachment: "paperclip"
        case .date: "calendar"
        case .account: "person.crop.circle"
        }
    }
}

/// Shared geometry and fill for search refinement and scope chips.
enum MailSearchRefinementChip {
    /// A phone's chip is a finger's tap, the Mac's a pointer's.
    #if os(iOS)
    static let chipHeight: CGFloat = 32
    #else
    static let chipHeight: CGFloat = 24
    #endif
    static let fill = PlainpostTokens.Palette.dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.04, darkAlpha: 0.06)
    /// A chip that is on (a narrowed Scope): the accent's quiet tint, its text in the accent.
    static let onFill = PlainpostTokens.Palette.dynamic(
        light: 0x0A5BC4, dark: 0x5AA2F5, lightAlpha: 0.10, darkAlpha: 0.16
    )

    /// One chip: a glyph, the title and a menu's chevron on the quiet fill (the accent's tint
    /// while on).
    static func chipLabel(systemImage: String, title: String, menu: Bool, isOn: Bool = false) -> some View {
        let shape = RoundedRectangle(cornerRadius: MailSearchModeSwitch.radius, style: .continuous)
        return HStack(spacing: 5) {
            Image(systemName: systemImage)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs))
                .accessibilityHidden(true)
            Text(title)
                .font(PlainpostTokens.Typography.footnote)
                .lineLimit(1)
            if menu {
                Image(systemName: "chevron.down")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                    .accessibilityHidden(true)
            }
        }
        .foregroundStyle(isOn ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.secondaryText)
        .padding(.horizontal, 9)
        .frame(height: chipHeight)
        .background(isOn ? onFill : fill, in: shape)
        .contentShape(shape)
    }
}

/// The refinements as one quiet row of chips above the results: grey text and glyphs on a faint
/// fill, no borders, so they read as suggestions rather than controls competing with the rows.
struct MailSearchRefinementRow<Leading: View>: View {
    let refinements: [MailSearchRefinement]
    let apply: (MailSearchRefinementApplication) -> Void
    /// The row's first chip: the Mac's Scope menu, the iPhone's result type.
    let leading: Leading

    init(
        refinements: [MailSearchRefinement],
        apply: @escaping (MailSearchRefinementApplication) -> Void,
        @ViewBuilder leading: () -> Leading
    ) {
        self.refinements = refinements
        self.apply = apply
        self.leading = leading()
    }

    var body: some View {
        ScrollView(.horizontal) {
            HStack(spacing: 6) {
                #if os(macOS)
                // The iPhone's row needs no caption: it sits alone under the field.
                Text("Refine")
                    .font(PlainpostTokens.Typography.sectionHeader)
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    .padding(.trailing, 4)
                #endif
                leading
                ForEach(refinements) { refinement in
                    if let application = refinement.application {
                        Button { apply(application) } label: {
                            MailSearchRefinementChip.chipLabel(
                                systemImage: refinement.systemImage, title: refinement.title, menu: false
                            )
                        }
                        .buttonStyle(.plain)
                    } else {
                        MailSearchRefinementMenu(refinement: refinement, apply: apply)
                            .equatable()
                    }
                }
            }
        }
        .scrollIndicators(.hidden)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Refine search")
        .accessibilityIdentifier("search.refinements")
    }
}

extension MailSearchRefinementRow where Leading == EmptyView {
    init(
        refinements: [MailSearchRefinement],
        apply: @escaping (MailSearchRefinementApplication) -> Void
    ) {
        self.init(refinements: refinements, apply: apply, leading: { EmptyView() })
    }
}

/// Isolated refinement filter menu: equatable on the refinement value so streaming search hits
/// don't rebuild an open chip menu.
private struct MailSearchRefinementMenu: View, Equatable {
    let refinement: MailSearchRefinement
    let apply: (MailSearchRefinementApplication) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.refinement == rhs.refinement
    }

    var body: some View {
        Menu {
            ForEach(refinement.options) { option in
                Button(option.title) { apply(option.application) }
            }
        } label: {
            MailSearchRefinementChip.chipLabel(
                systemImage: refinement.systemImage, title: refinement.title, menu: true
            )
        }
        .menuIndicator(.hidden)
        .buttonStyle(.plain)
        .fixedSize()
    }
}
