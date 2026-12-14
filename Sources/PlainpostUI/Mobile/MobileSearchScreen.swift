#if os(iOS)
import PlainpostCore
import SwiftUI

/// Search across every mailbox. The field is the screen's header, with Cancel to leave; while
/// it has the keyboard, suggestions lead and the live hits follow. With the keyboard down the
/// result type and the refine chips head the hits, rows like the mail list's with the matches
/// marked. A hit pushes its conversation; Back returns to the same results.
struct MobileSearchScreen: View {
    let session: MailSession
    /// The one account Search covers; nil for all mail.
    let scopeTitle: String?
    let openHit: (MailSearchHit) -> Void
    @ObservedObject private var search: MailSearchViewModel
    @FocusState private var isFieldFocused: Bool
    /// The field takes the keyboard on the way in once, not again on the way back from a hit.
    @State private var hasFocusedOnce = false
    @Environment(\.dismiss) private var dismiss

    init(session: MailSession, scopeTitle: String? = nil, openHit: @escaping (MailSearchHit) -> Void) {
        self.session = session
        self.scopeTitle = scopeTitle
        self.openHit = openHit
        _search = ObservedObject(wrappedValue: session.mailSearch)
    }

    private var suggestions: [MailSearchSuggestionRow] {
        MailSearchSuggestions.compactRows(query: search.query, sections: search.suggestions, canAskMail: session.search.askMailAction != nil)
    }

    /// Suggestions while typing, and before any search ran; once one ran and the keyboard is
    /// down, the hits have the screen.
    private var showsSuggestions: Bool {
        !suggestions.isEmpty && (isFieldFocused || !showsResultControls)
    }

    var body: some View {
        List {
            if showsSuggestions {
                // Dense: the row is its 44-point tap target, with no list padding around it.
                ForEach(suggestions) { suggestionRow($0).listRowInsets(.vertical, 0) }
            }
            if showsResultControls, !isFieldFocused {
                // The result type, then the refinements: one row of chips under the field, running
                // to the screen's edge.
                MailSearchRefinementRow(
                    refinements: search.refinements,
                    apply: search.applyRefinement
                ) {
                    MailSearchModeChip(mode: $search.mode)
                }
                .contentMargins(.horizontal, 16, for: .scrollContent)
                .listRowSeparator(.hidden)
                .listRowInsets(EdgeInsets(top: 2, leading: 0, bottom: 8, trailing: 0))
            }
            ForEach(search.rows) { hit in
                let presentation = MailSearchResultRowPresentation.make(hit)
                Button { openHit(hit) } label: { MobileSearchHitRow(row: presentation).equatable() }
                    .buttonStyle(.plain)
                    .listRowInsets(.leading, MobileMailRow.leadingListInset)
                    .accessibilityLabel(presentation.accessibilityLabel)
                    .accessibilityValue(presentation.accessibilityValue)
                    .accessibilityIdentifier("search.result.\(hit.id)")
                    .onAppear { search.loadNextPageIfNeeded(after: hit.id) }
            }
            status
        }
        .listStyle(.plain)
        // The floating nav covers this much of the screen.
        .contentMargins(.bottom, MobileBottomNav.reservedHeight, for: .scrollContent)
        // Below the system's 52-point floor, so a suggestion row can be 44.
        .environment(\.defaultMinListRowHeight, 44)
        .scrollDismissesKeyboard(.immediately)
        .safeAreaInset(edge: .top, spacing: 0) { header }
        // The field is the header: no title bar over it, and Cancel is the one way out.
        .navigationTitle("Search")
        .toolbar(.hidden, for: .navigationBar)
        .onAppear {
            search.prepareInitialSearchSuggestions()
            guard !hasFocusedOnce else { return }
            hasFocusedOnce = true
            isFieldFocused = true
        }
    }

    private var header: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            SearchField(style: .glass, clear: clearAction) { field }
            Button("Cancel") { dismiss() }
                .font(PlainpostTokens.Typography.body)
                .foregroundStyle(.primary)
                .accessibilityIdentifier("search.cancel")
        }
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.top, PlainpostTokens.Spacing.xs)
        .padding(.bottom, PlainpostTokens.Spacing.s)
        .background(PlainpostTokens.Palette.windowBackground)
    }

    private var prompt: String {
        if let scopeTitle { return "Search \(scopeTitle)" }
        return "Search all mail"
    }

    private var field: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            Image(systemName: "magnifyingglass")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m))
                .foregroundStyle(.secondary)
                .accessibilityHidden(true)
            TextField(prompt, text: $search.query)
                .focused($isFieldFocused)
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .submitLabel(.search)
                .onSubmit { search.submit() }
                .accessibilityAddTraits(.isSearchField)
                .accessibilityIdentifier("search.field")
        }
    }

    /// ✕ while there's a query: it empties the field and keeps the keyboard.
    private var clearAction: (() -> Void)? {
        guard !search.query.isEmpty else { return nil }
        return {
            search.query = ""
            isFieldFocused = true
        }
    }

    /// The result type and the chips show once a search ran (its results, kept while the next one runs, or none),
    /// under the suggestions the field keeps up beside them.
    private var showsResultControls: Bool {
        switch search.state {
        case .results, .empty, .searching: return true
        case .initial, .suggesting, .rebuilding, .invalid, .unavailable: return false
        }
    }

    @ViewBuilder
    private func suggestionRow(_ suggestion: MailSearchSuggestionRow) -> some View {
        switch suggestion {
        case let .askMail(query):
            if let title = MailSearchAskMailCard.title(for: query) {
                Button { session.search.askMailAction?() } label: {
                    Label(title, systemImage: "sparkles")
                }
                .frame(minHeight: 44)
                .accessibilityIdentifier("search.suggestion.ask-mail")
            }
        case let .person(item):
            Button { apply(item, submits: false) } label: {
                HStack {
                    Label(item.title, systemImage: "person.crop.circle")
                    Spacer()
                    Text("from").font(.footnote).foregroundStyle(.secondary)
                }
            }
            .frame(minHeight: 44)
        case .hasAttachment:
            Button { search.query = MailSearchSuggestions.addingFilter(MailSearchSuggestions.hasAttachmentFilter, to: search.query) } label: {
                Label("Has attachment", systemImage: "paperclip")
            }
            .frame(minHeight: 44)
            .accessibilityIdentifier("search.suggestion.has-attachment")
        case let .recent(item):
            Button { apply(item, submits: true) } label: {
                Label(item.title, systemImage: "clock.arrow.circlepath")
            }
            .frame(minHeight: 44)
        }
    }

    private func apply(_ item: MailSearchSuggestionItem, submits: Bool) {
        guard let current = search.validatedSuggestionForApplication(item) else { return }
        // The search field reports no caret: a suggestion without a range replaces the query.
        search.query = MailSearchSuggestions.applying(current, to: search.query).text
        if submits { search.submit() }
    }

    @ViewBuilder
    private var status: some View {
        switch search.state {
        case .searching(retainingResults: false):
            ProgressView().frame(maxWidth: .infinity)
        case .empty:
            EmptyState("No Results for “\(search.query.trimmingCharacters(in: .whitespacesAndNewlines))”", systemImage: "magnifyingglass",
                           message: "Check the spelling or try a new search.", tint: MailEmptyStateTint.neutral)
                .padding(.vertical, 48)
                .listRowSeparator(.hidden)
                .accessibilityIdentifier("search.empty")
            askMailRow
            bodySearchNote
        case let .invalid(message):
            Text(message).foregroundStyle(.secondary)
        case .rebuilding:
            Label("Rebuilding the search index…", systemImage: "arrow.triangle.2.circlepath").foregroundStyle(.secondary)
        case .unavailable:
            Text("Search is unavailable right now. Try again in a moment.").foregroundStyle(.secondary)
        case .results:
            if search.isSearchingProvider {
                LoadingRow(PlainpostSyncCopy.searchingMoreMessages)
                    .frame(maxWidth: .infinity)
                    .listRowSeparator(.hidden)
                    .accessibilityIdentifier("search.searching-older")
            }
            askMailRow
            bodySearchNote
        case .initial, .suggesting, .searching(retainingResults: true):
            EmptyView()
        }
    }

    /// After the hits, with the keyboard down: Ask Mail, for what a search can't answer.
    @ViewBuilder
    private var askMailRow: some View {
        if !isFieldFocused,
           MailSearchPresentation.showsAskMail(in: search.state),
           let askMail = session.search.askMailAction,
           MailSearchAskMailCard.title(for: search.query) != nil {
            MailSearchAskMailCard(query: search.query, action: askMail)
                .listRowSeparator(.hidden)
                .listRowInsets(EdgeInsets(top: PlainpostTokens.Spacing.l, leading: 16, bottom: 0, trailing: 16))
        }
    }

    /// Whether the search looked inside messages or older server mail, after its last page, with a Sync Settings
    /// link when only downloaded mail could be searched: a quiet line under everything, centred.
    @ViewBuilder
    private var bodySearchNote: some View {
        if let note = search.bodySearchNote {
            MailSearchFooterNoteView(
                note: note,
                openSyncSettings: session.search.openSyncSettings,
                centered: true
            )
            .padding(.horizontal, PlainpostTokens.Spacing.xl)
            .listRowSeparator(.hidden)
            .listRowInsets(EdgeInsets(top: PlainpostTokens.Spacing.l, leading: 16, bottom: PlainpostTokens.Spacing.l, trailing: 16))
        }
    }
}

/// A search hit as a mail list row (`MobileMailRow`'s type, unread dot gutter and spacing):
/// unread dot, sender and date, subject, then the matching text, each match on the shared amber
/// mark. What it shows comes from `MailSearchResultRowPresentation`, the Mac's result row's too.
private struct MobileSearchHitRow: View, Equatable {
    let row: MailSearchResultRowPresentation
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    /// Matches `MobileMailRow`: keeps the unread dot centred on the sender's line at every text size.
    @ScaledMetric(relativeTo: .headline) private var titleLineMiddle: CGFloat = 6

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.row == rhs.row
    }

    private var isLarge: Bool { dynamicTypeSize.isAccessibilitySize }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: MobileMailRow.unreadDotSpacing) {
            Circle()
                .fill(row.isUnread ? PlainpostTokens.Palette.accent : Color.clear)
                .frame(width: MobileMailRow.unreadDotSize, height: MobileMailRow.unreadDotSize)
                .alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + titleLineMiddle }
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                header(row)
                MailSearchMatchRenderer.text(row.subject, weight: row.isUnread ? .semibold : .regular, color: PlainpostTokens.Palette.primaryText)
                    .font(.subheadline)
                    .lineLimit(isLarge ? nil : 1)
                    .textRenderer(MailSearchMatchRenderer(fill: MailSearchMatchRenderer.matchFill))
                if !row.snippet.isEmpty {
                    MailSearchMatchRenderer.text(row.snippet, color: PlainpostTokens.Palette.secondaryText)
                        .font(.subheadline)
                        .lineLimit(isLarge ? nil : 2)
                        .textRenderer(MailSearchMatchRenderer(fill: MailSearchMatchRenderer.matchFill))
                }
            }
            // Separators start under the text, not under the dot's gutter, as in `MobileMailRow`.
            .alignmentGuide(.listRowSeparatorLeading) { $0[.leading] }
            .alignmentGuide(.listRowSeparatorTrailing) { $0[.trailing] }
        }
        .padding(.vertical, 4)
        .frame(minHeight: 44)
        .contentShape(Rectangle())
    }

    @ViewBuilder
    private func header(_ row: MailSearchResultRowPresentation) -> some View {
        if isLarge {
            VStack(alignment: .leading, spacing: 2) {
                HStack(alignment: .firstTextBaseline, spacing: 4) {
                    Text(row.senderName).font(.headline)
                    if let count = row.threadCount {
                        Text(count, format: .number).font(.footnote).foregroundStyle(.secondary)
                    }
                }
                HStack(alignment: .firstTextBaseline, spacing: 4) {
                    Text(row.dateLabel).font(.footnote.monospacedDigit()).foregroundStyle(.secondary)
                    markers(row)
                }
            }
        } else {
            HStack(alignment: .firstTextBaseline, spacing: 4) {
                Text(row.senderName).font(.headline).lineLimit(1)
                if let count = row.threadCount {
                    Text(count, format: .number).font(.footnote).foregroundStyle(.secondary)
                }
                Spacer(minLength: 4)
                markers(row)
                Text(row.dateLabel).font(.footnote.monospacedDigit()).foregroundStyle(.secondary).fixedSize()
            }
        }
    }

    @ViewBuilder
    private func markers(_ row: MailSearchResultRowPresentation) -> some View {
        if row.isFlagged {
            Image(systemName: "star.fill").font(.caption).foregroundStyle(MailboxRowStyle.starColor)
                .accessibilityHidden(true)
        }
        if row.hasAttachments {
            Image(systemName: "paperclip").font(.caption).foregroundStyle(.secondary)
                .accessibilityHidden(true)
        }
    }
}
#endif
