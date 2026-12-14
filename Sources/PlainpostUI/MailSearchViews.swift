import SwiftUI
import PlainpostCore

struct MailSearchTip: Equatable {
    let insertion: String
    let description: String
    let systemImage: String
    let tint: Color

    static let reference: [MailSearchTip] = MailSearchFieldRegistry.all.compactMap { field in
        guard let insertion = field.examples.first else { return nil }
        return MailSearchTip(
            insertion: insertion,
            description: field.description,
            systemImage: symbol(for: field.name),
            tint: tint(for: field.name)
        )
    }

    private static func symbol(for field: String) -> String {
        switch field {
        case "from", "to", "cc", "bcc", "participants": "person.2"
        case "subject": "textformat"
        case "filename", "has", "with": "paperclip"
        case "is": "checkmark.circle"
        case "in", "mailbox": "tray"
        default: "calendar"
        }
    }

    private static func tint(for field: String) -> Color {
        switch field {
        case "from", "to", "cc", "bcc", "participants": PlainpostTokens.Palette.accent
        case "filename", "has", "with": .green
        case "in", "mailbox": .orange
        case "since", "after", "before", "on", "date": .red
        default: PlainpostTokens.Palette.secondaryText
        }
    }
}

struct MailSearchTextRun: Equatable, Identifiable {
    let text: String
    let isHighlighted: Bool

    var id: String { "\(isHighlighted):\(text.utf8.count):\(text)" }
}

struct MailSearchEditableToken: Equatable, Identifiable {
    let text: String
    let sourceRange: MailSearchTextRange

    var id: String { "\(sourceRange.location):\(sourceRange.length):\(text)" }
}

struct MailSearchResultAccessibility: Equatable {
    let label: String
    let value: String
}

enum MailSearchScopeSelection {
    static func isAll(_ scope: MailSearchSelectionScope) -> Bool {
        scope.accountIDs.isEmpty && scope.mailboxIDs.isEmpty
    }

    static func reset(_: MailSearchSelectionScope) -> MailSearchSelectionScope {
        MailSearchSelectionScope()
    }

    static func togglingAccount(
        _ accountID: AccountID,
        in scope: MailSearchSelectionScope
    ) -> MailSearchSelectionScope {
        var accountIDs = scope.accountIDs
        if let index = accountIDs.firstIndex(of: accountID) {
            accountIDs.remove(at: index)
        } else {
            accountIDs.append(accountID)
        }
        return MailSearchSelectionScope(
            accountIDs: accountIDs,
            mailboxIDs: scope.mailboxIDs
        )
    }

    static func togglingMailbox(
        _ mailboxID: MailboxID,
        in scope: MailSearchSelectionScope
    ) -> MailSearchSelectionScope {
        var mailboxIDs = scope.mailboxIDs
        if let index = mailboxIDs.firstIndex(of: mailboxID) {
            mailboxIDs.remove(at: index)
        } else {
            mailboxIDs.append(mailboxID)
        }
        return MailSearchSelectionScope(
            accountIDs: scope.accountIDs,
            mailboxIDs: mailboxIDs
        )
    }
}

enum MailSearchEffectiveScope {
    static func isExactlyOneAccount(
        _ scope: MailSearchSelectionScope,
        mailboxes: [MailSearchMailbox]
    ) -> Bool {
        var accountIDs = Set(scope.accountIDs)
        let owners = Dictionary(
            mailboxes.map { ($0.id, $0.accountID) },
            uniquingKeysWith: { current, _ in current }
        )
        for mailboxID in scope.mailboxIDs {
            guard let owner = owners[mailboxID] else { return false }
            accountIDs.insert(owner)
        }
        return accountIDs.count == 1
    }
}

enum MailSearchSuggestionNavigator {
    static func move(
        from selectedID: String?,
        command: MailSearchKeyboardCommand,
        ids: [String]
    ) -> String? {
        guard !ids.isEmpty else { return nil }
        let movesBackward = command == .up || command == .cycleBackward
        guard let selectedID, let index = ids.firstIndex(of: selectedID) else {
            return movesBackward ? ids.last : ids.first
        }
        if movesBackward {
            return ids[(index - 1 + ids.count) % ids.count]
        }
        return ids[(index + 1) % ids.count]
    }
}

enum MailSearchReturnOrigin {
    case queryField
    case results
}

enum MailSearchReturnAction: Equatable {
    case applySuggestion(MailSearchSuggestionItem)
    case askMail
    case openResult(MailSearchHit)
    case submitSearch
}

enum MailSearchPresentation {
    static let examples = MailSearchTip.reference

    static func accountAccessibilityLabel(_ account: MailSearchAccount) -> String {
        "Search \(account.displayName), \(account.email)"
    }

    static func mailboxAccessibilityLabel(
        _ mailbox: MailSearchMailbox,
        accounts: [MailSearchAccount]
    ) -> String {
        guard let account = accounts.first(where: { $0.id == mailbox.accountID }) else {
            return "Search mailbox \(mailbox.displayName)"
        }
        return "Search mailbox \(mailbox.displayName), \(account.displayName) account"
    }

    static func mailboxDisplayLabel(
        _ mailbox: MailSearchMailbox,
        accounts: [MailSearchAccount]
    ) -> String {
        let configuredName = accounts.first(where: { $0.id == mailbox.accountID })?
            .displayName
            .trimmingCharacters(in: .whitespacesAndNewlines)
        let accountName = configuredName.flatMap { $0.isEmpty ? nil : $0 }
            ?? mailbox.accountID.rawValue
        return "\(accountName) — \(mailbox.displayName)"
    }

    static func scopeAccessibilityValue(
        _ scope: MailSearchSelectionScope,
        accounts: [MailSearchAccount],
        mailboxes: [MailSearchMailbox]
    ) -> String {
        let accountNames = scope.accountIDs.map { accountID in
            accounts.first(where: { $0.id == accountID })?.displayName ?? accountID.rawValue
        }
        let mailboxNames = scope.mailboxIDs.map { mailboxID in
            guard let mailbox = mailboxes.first(where: { $0.id == mailboxID }) else {
                return mailboxID.rawValue
            }
            return mailboxDisplayLabel(mailbox, accounts: accounts)
        }
        if accountNames.isEmpty, mailboxNames.isEmpty { return "All accounts and mailboxes" }
        if accountNames.isEmpty { return "Mailboxes " + mailboxNames.joined(separator: ", ") }
        if mailboxNames.isEmpty { return "Accounts " + accountNames.joined(separator: ", ") }
        return "Accounts \(accountNames.joined(separator: ", ")); mailboxes \(mailboxNames.joined(separator: ", "))"
    }

    /// The Mac's Scope chip in the Refine row: "Scope: All mail", the one account or mailbox
    /// it narrows to by name, else how many it narrows to.
    static func scopeChipTitle(
        _ scope: MailSearchSelectionScope,
        accounts: [MailSearchAccount],
        mailboxes: [MailSearchMailbox]
    ) -> String {
        let count = scope.accountIDs.count + scope.mailboxIDs.count
        guard count > 0 else { return "Scope: All mail" }
        guard count == 1 else { return "Scope: \(count) selected" }
        if let accountID = scope.accountIDs.first {
            return "Scope: " + (accounts.first(where: { $0.id == accountID })?.displayName ?? accountID.rawValue)
        }
        let mailboxID = scope.mailboxIDs[0]
        return "Scope: " + (mailboxes.first(where: { $0.id == mailboxID })?.displayName ?? mailboxID.rawValue)
    }

    static func tipAccessibilityLabel(_ tip: MailSearchTip) -> String {
        "Insert \(tip.insertion)"
    }

    static func resultAccountDisplayName(
        _ accountID: AccountID,
        accountDisplayNames: [AccountID: String]
    ) -> String {
        guard let displayName = accountDisplayNames[accountID]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
              !displayName.isEmpty else {
            return accountID.rawValue
        }
        return displayName
    }

    static func resultAccountAccessibilityLabel(
        _ accountID: AccountID,
        accountDisplayNames: [AccountID: String]
    ) -> String {
        "account \(resultAccountDisplayName(accountID, accountDisplayNames: accountDisplayNames))"
    }

    static func suggestionForReturn(
        sections: [MailSearchSuggestionSection],
        selectedID: String?,
        isVisible: Bool
    ) -> MailSearchSuggestionItem? {
        guard isVisible, let selectedID else { return nil }
        return sections.lazy.flatMap(\.items).first { $0.id == selectedID }
    }

    static func suggestionIDs(
        sections: [MailSearchSuggestionSection],
        query: String,
        canAskMail: Bool
    ) -> [String] {
        var ids = sections.flatMap { $0.items.map(\.id) }
        if !ids.isEmpty, canAskMail, MailSearchAskMailCard.title(for: query) != nil {
            ids.append(MailSearchAskMailCard.suggestionID)
        }
        return ids
    }

    static func actionForReturn(
        sections: [MailSearchSuggestionSection],
        selectedID: String?,
        isVisible: Bool,
        hit: MailSearchHit?,
        origin: MailSearchReturnOrigin,
        query: String = "",
        canAskMail: Bool = false
    ) -> MailSearchReturnAction {
        if let suggestion = suggestionForReturn(
            sections: sections, selectedID: selectedID, isVisible: isVisible
        ) {
            return .applySuggestion(suggestion)
        }
        if isVisible, canAskMail, selectedID == MailSearchAskMailCard.suggestionID,
           MailSearchAskMailCard.title(for: query) != nil {
            return .askMail
        }
        if case .results = origin, let hit { return .openResult(hit) }
        return .submitSearch
    }

    static func showsAskMail(in state: MailSearchViewState) -> Bool {
        switch state {
        case .initial, .empty, .results: true
        case .suggesting, .searching, .invalid, .rebuilding, .unavailable: false
        }
    }

    static func showsRetainedLoading(in state: MailSearchViewState) -> Bool {
        if case .searching(retainingResults: true) = state { return true }
        return false
    }

    static func highlightedRuns(for snippet: MailSearchSnippet) -> [MailSearchTextRun] {
        let source = snippet.text as NSString
        var cursor = 0
        var runs: [MailSearchTextRun] = []
        for value in snippet.highlights {
            guard value.location >= cursor,
                  value.length > 0,
                  value.location <= source.length,
                  value.length <= source.length - value.location else {
                return [MailSearchTextRun(text: snippet.text, isHighlighted: false)]
            }
            let range = NSRange(location: value.location, length: value.length)
            guard source.rangeOfComposedCharacterSequences(for: range) == range else {
                return [MailSearchTextRun(text: snippet.text, isHighlighted: false)]
            }
            if value.location > cursor {
                runs.append(MailSearchTextRun(
                    text: source.substring(with: NSRange(
                        location: cursor,
                        length: value.location - cursor
                    )),
                    isHighlighted: false
                ))
            }
            runs.append(MailSearchTextRun(
                text: source.substring(with: range),
                isHighlighted: true
            ))
            cursor = value.location + value.length
        }
        if cursor < source.length {
            runs.append(MailSearchTextRun(
                text: source.substring(from: cursor),
                isHighlighted: false
            ))
        }
        if runs.isEmpty {
            return [MailSearchTextRun(text: snippet.text, isHighlighted: false)]
        }
        return runs
    }

    /// The field tokens (`field:value`, `field:(…)`) among a query's presentation tokens, with their source text.
    static func editableTokens(
        in query: String, presentationTokens tokens: [MailSearchPresentationToken]
    ) -> [MailSearchEditableToken] {
        let source = query as NSString
        var result: [MailSearchEditableToken] = []
        var index = 0
        while index + 2 < tokens.count {
            let field = tokens[index]
            let colon = tokens[index + 1]
            guard field.kind == .filter,
                  colon.kind == .filter,
                  colon.text == ":" else {
                index += 1
                continue
            }
            let value = tokens[index + 2]
            let valueEndIndex: Int
            if value.kind == .grouping, value.text == "(" {
                var depth = 0
                var cursor = index + 2
                var closingIndex: Int?
                while cursor < tokens.count {
                    if tokens[cursor].kind == .grouping {
                        if tokens[cursor].text == "(" {
                            depth += 1
                        } else if tokens[cursor].text == ")" {
                            depth -= 1
                            if depth == 0 {
                                closingIndex = cursor
                                break
                            }
                        }
                    }
                    cursor += 1
                }
                guard let closingIndex else {
                    index += 1
                    continue
                }
                valueEndIndex = closingIndex
            } else if value.kind == .text || value.kind == .phrase {
                valueEndIndex = index + 2
            } else {
                index += 1
                continue
            }
            let lastValue = tokens[valueEndIndex]
            let end = lastValue.sourceRange.location + lastValue.sourceRange.length
            let range = MailSearchTextRange(
                location: field.sourceRange.location,
                length: end - field.sourceRange.location
            )
            guard range.location >= 0,
                  range.length > 0,
                  range.location <= source.length,
                  range.length <= source.length - range.location else {
                index += 1
                continue
            }
            let nsRange = NSRange(location: range.location, length: range.length)
            guard source.rangeOfComposedCharacterSequences(for: nsRange) == nsRange else {
                index += 1
                continue
            }
            result.append(MailSearchEditableToken(
                text: source.substring(with: nsRange),
                sourceRange: range
            ))
            index = valueEndIndex + 1
        }
        return result
    }

    static func resultAccessibility(
        for hit: MailSearchHit,
        showsAccount: Bool,
        accountDisplayNames: [AccountID: String],
        mailboxDisplayNames: [MailboxID: String],
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> MailSearchResultAccessibility {
        let label: String
        var parts: [String]
        switch hit {
        case .conversation(let conversation):
            label = conversation.subject.isEmpty ? "No subject" : conversation.subject
            parts = [joinedNames(conversation.participants)]
            if let date = conversation.latestActivity {
                parts.append("latest activity \(resultDate(date, calendar: calendar, locale: locale))")
            }
            parts.append(count(conversation.matchingMessageCount, singular: "matching message", plural: "matching messages"))
            parts.append(count(conversation.totalMessageCount, singular: "total message", plural: "total messages"))
            if conversation.unreadMessageCount > 0 {
                parts.append("\(conversation.unreadMessageCount) unread")
            } else {
                parts.append("read")
            }
            if conversation.hasAttachments { parts.append("has attachments") }
            if conversation.hasDocuments { parts.append("has documents") }
        case .message(let message):
            label = message.subject.isEmpty ? "No subject" : message.subject
            let sender = message.senderDisplayName?.trimmingCharacters(in: .whitespacesAndNewlines)
            parts = [sender?.isEmpty == false ? sender! : message.sender.rawValue]
            if !message.recipients.isEmpty {
                parts.append("to \(joinedNames(message.recipients.map(\.rawValue)))")
            }
            if let date = message.sentAt {
                parts.append("sent \(resultDate(date, calendar: calendar, locale: locale))")
            }
            if !message.mailboxIDs.isEmpty {
                let names = message.mailboxIDs.map {
                    mailboxDisplayNames[$0] ?? $0.rawValue
                }
                let prefix = names.count == 1 ? "mailbox" : "mailboxes"
                parts.append("\(prefix) \(joinedNames(names))")
            }
            parts.append(message.isUnread ? "unread" : "read")
            if message.isFlagged { parts.append("flagged") }
            if message.isDelegated { parts.append("delegated") }
            if message.hasAttachments { parts.append("has attachments") }
            if message.hasDocuments { parts.append("has documents") }
        }

        if showsAccount {
            let accountID: AccountID = switch hit {
            case .conversation(let conversation): conversation.accountID
            case .message(let message): message.accountID
            }
            parts.append(resultAccountAccessibilityLabel(
                accountID,
                accountDisplayNames: accountDisplayNames
            ))
        }
        let snippet = switch hit {
        case .conversation(let conversation): conversation.snippet.text
        case .message(let message): message.snippet.text
        }
        if !snippet.isEmpty { parts.append("snippet \(snippet)") }
        return MailSearchResultAccessibility(
            label: label,
            value: parts.filter { !$0.isEmpty }.joined(separator: ", ")
        )
    }

    private static func resultDate(
        _ date: Date,
        calendar: Calendar,
        locale: Locale
    ) -> String {
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.locale = locale
        formatter.timeZone = calendar.timeZone
        formatter.setLocalizedDateFormatFromTemplate("dMMMy")
        return formatter.string(from: date)
    }

    private static func count(_ value: Int, singular: String, plural: String) -> String {
        "\(value) \(value == 1 ? singular : plural)"
    }

    private static func joinedNames(_ names: [String]) -> String {
        switch names.count {
        case 0: "Conversation"
        case 1: names[0]
        case 2: "\(names[0]) and \(names[1])"
        default: "\(names.dropLast().joined(separator: ", ")), and \(names.last!)"
        }
    }

    static func tipColumns(_ tips: [MailSearchTip], count requestedCount: Int) -> [[MailSearchTip]] {
        guard !tips.isEmpty else { return [] }
        let columnCount = min(tips.count, max(1, requestedCount))
        let baseCount = tips.count / columnCount
        let remainder = tips.count % columnCount
        var nextIndex = 0

        return (0..<columnCount).map { columnIndex in
            let itemCount = baseCount + (columnIndex < remainder ? 1 : 0)
            defer { nextIndex += itemCount }
            return Array(tips[nextIndex..<(nextIndex + itemCount)])
        }
    }
}

public struct MailSearchWorkspace: View {
    @ObservedObject private var viewModel: MailSearchViewModel
    private let close: () -> Void
    private let openResult: (MessageID) -> Void
    private let askMail: (() -> Void)?
    private let openSyncSettings: (([AccountID]) -> Void)?
    private let forceSearchFocusAppearance: Bool

    @State private var focusGeneration = 0
    @State private var insertionRequest: MailSearchInsertionRequest?
    @State private var searchIsFocused = false
    @State private var selectedSuggestionID: String?
    @State private var suggestionsDismissed = false
    /// Whether the header sits right beside the rail (no pinned drawer between), so in the
    /// title bar band it keeps clear of the traffic lights as the list header does.
    private let besideRail: Bool
    #if os(macOS)
    /// The title bar band the header sits in (`mailTitleBarBand()`), 0 under it.
    @Environment(\.mailTitleBarInset) private var titleBarInset
    /// The context column over the results' trailing side (`AskMailSidePanel`): search ends at
    /// it, as the inbox's rows do.
    @Environment(\.mailboxTrailingOverlayInset) private var trailingOverlayInset
    #endif

    public init(
        viewModel: MailSearchViewModel,
        close: @escaping () -> Void,
        openResult: @escaping (MessageID) -> Void,
        askMail: (() -> Void)? = nil,
        openSyncSettings: (([AccountID]) -> Void)? = nil,
        forceSearchFocusAppearance: Bool = false,
        besideRail: Bool = false
    ) {
        self.besideRail = besideRail
        self.viewModel = viewModel
        self.close = close
        self.openResult = openResult
        self.askMail = askMail
        self.openSyncSettings = openSyncSettings
        self.forceSearchFocusAppearance = forceSearchFocusAppearance
    }

    public var body: some View {
        VStack(spacing: 0) {
            searchHeader
            ZStack(alignment: .top) {
                workspaceContent
                if showsSuggestionPopover {
                    MailSearchSuggestionPopover(
                        sections: orderedSuggestions,
                        selectedID: selectedSuggestionID,
                        query: viewModel.query,
                        askMail: askMail == nil ? nil : { triggerAskMailFromPopover() },
                        select: applySuggestion
                    )
                    .padding(.horizontal, searchSuggestionInset)
                    .padding(.top, PlainpostTokens.Spacing.xxs)
                    // Under the field, its leading edge on the field's.
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .zIndex(4)
                }
            }
        }
        #if os(macOS)
        .padding(.trailing, trailingOverlayInset)
        // The mail list's surface, so search and the list are one place.
        .background(PlainpostTokens.Palette.canvas)
        #else
        .background(PlainpostTokens.Palette.windowBackground)
        #endif
        .foregroundStyle(PlainpostTokens.Palette.primaryText)
        .onAppear {
            focusGeneration &+= 1
            viewModel.prepareInitialSearchSuggestions()
        }
        .onChange(of: viewModel.query) { _, _ in
            suggestionsDismissed = false
            selectedSuggestionID = nil
        }
        .onChange(of: viewModel.suggestions) { _, _ in
            selectedSuggestionID = nil
        }
        .onKeyPress(.escape) {
            close()
            return .handled
        }
        #if os(macOS)
        .onExitCommand(perform: close)
        .focusSection()
        #endif
        .accessibilityElement(children: .contain)
    }

    /// ✕ in the field while there's a query.
    private var clearAction: (() -> Void)? {
        viewModel.query.isEmpty ? nil : { clearSearch() }
    }

    private var searchHeader: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                // The app's one back glyph, the reader's, in its quiet icon style.
                Button(action: close) {
                    PlainpostIconGlyph(systemImage: "arrow.left")
                }
                .buttonStyle(.plain)
                .plainpostIconControl(.tile)
                .help("Back to mail (Esc)")
                .accessibilityLabel("Back to mail")

                // The app's one search field chrome (`SearchField(.inline)`): a soft fill, and
                // while focused a 1 pt hairline and a soft accent glow, not a heavy ring.
                SearchField(style: .inline, isFocused: showsSearchFocus, clear: clearAction) {
                    MailSearchTextField(
                        text: $viewModel.query,
                        focusGeneration: focusGeneration,
                        insertionRequest: insertionRequest,
                        onSubmit: { submit(origin: searchFieldReturnOrigin) },
                        onCommand: handleKeyboardCommand,
                        onSelectionChange: viewModel.updateTextSelection,
                        onFocusChange: { isFocused in
                            searchIsFocused = isFocused
                            if isFocused {
                                viewModel.prepareInitialSearchSuggestions()
                            }
                        }
                    )
                } trailing: {
                    #if os(iOS)
                    accountMenu
                    #endif
                }

                #if !os(iOS)
                // The field takes the row up to the result-type switch (r8 panel: a 545 pt field
                // stopped mid-window over empty toolbar); Scope sits in the Refine row below.
                MailSearchModeSwitch(mode: $viewModel.mode)
                    .padding(.leading, PlainpostTokens.Spacing.xs)
                #endif
            }
            #if os(macOS)
            // The header ends where the capped result rows do (they start at the list's margin).
            .frame(
                maxWidth: max(0, MacMailRowNativePainter.rowInset + MailboxListMetrics.maxRowWidth - searchContentInset),
                alignment: .leading
            )
            #endif

            #if os(macOS)
            // Scope first, then the refinements: one chip row under the field, in the results,
            // tips and empty states alike.
            MailSearchRefinementRow(
                refinements: showsRefinements ? refinements : [],
                apply: applyRefinement
            ) {
                accountMenu
            }
            // "Refine" on the results' text edge, over the count and the senders.
            .padding(.leading, max(0, MailSearchResultList.headerInset - searchContentInset))
            .padding(.top, PlainpostTokens.Spacing.xxs)
            #endif
            #if os(iOS)
            MailSearchModeChip(mode: $viewModel.mode)
            #endif

            if !viewModel.scope.accountIDs.isEmpty || !viewModel.scope.mailboxIDs.isEmpty {
                ScrollView(.horizontal) {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        ForEach(viewModel.scope.accountIDs, id: \.self) { accountID in
                            MailSearchRemovableChip(
                                label: accountName(accountID),
                                systemImage: "person.crop.circle",
                                remove: { removeAccount(accountID) }
                            )
                        }
                        ForEach(viewModel.scope.mailboxIDs, id: \.self) { mailboxID in
                            MailSearchRemovableChip(
                                label: mailboxName(mailboxID),
                                systemImage: "tray",
                                remove: { removeMailbox(mailboxID) }
                            )
                        }
                    }
                    .padding(.leading, searchChipLeadingInset)
                }
                .scrollIndicators(.hidden)
                .accessibilityLabel("Search scope")
            }

            let tokens = viewModel.editableTokens
            if !tokens.isEmpty {
                ScrollView(.horizontal) {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        Text("Filters")
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        ForEach(tokens) { token in
                            MailSearchRemovableChip(
                                label: token.text,
                                systemImage: "line.3.horizontal.decrease.circle",
                                remove: { removeToken(token) }
                            )
                        }
                    }
                    .padding(.leading, searchChipLeadingInset)
                }
                .scrollIndicators(.hidden)
                .accessibilityLabel("Editable search filters")
            }
        }
        .padding(.leading, searchContentInset)
        .padding(.trailing, searchTrailingInset)
        .padding(.top, headerTopPadding)
        .padding(.bottom, PlainpostTokens.Spacing.s)
    }

    /// The field's height: a regular control, not a hero field, inset from the window's top
    /// edge and centred on the traffic lights' row in the title bar band.
    static let fieldHeight: CGFloat = SearchFieldLook.inlineHeight
    /// The back chevron and the gap after it, which the suggestions and chips line up past.
    private static let backColumn: CGFloat = 28 + 8

    /// The field's row centres where the list header's controls do: on the traffic lights in
    /// the title bar band, else on the header's usual row.
    private var headerTopPadding: CGFloat {
        #if os(iOS)
        20
        #else
        if titleBarInset > 0 {
            return max(0, ((titleBarInset - Self.fieldHeight) / 2).rounded(.down))
        }
        return max(0, MailHeaderMetrics.topPadding - (Self.fieldHeight - MailHeaderMetrics.controlSize) / 2)
        #endif
    }

    /// As the mail list header's leading inset, clear of the traffic lights beside the rail.
    private var searchContentInset: CGFloat {
        #if os(iOS)
        16
        #else
        MailHeaderMetrics.leadingPadding(titleBarInset: titleBarInset, besideRail: besideRail, standard: 14)
        #endif
    }

    private var searchTrailingInset: CGFloat {
        #if os(iOS)
        16
        #else
        14
        #endif
    }

    private var searchSuggestionInset: CGFloat {
        #if os(iOS)
        16
        #else
        searchContentInset + Self.backColumn
        #endif
    }

    private var searchChipLeadingInset: CGFloat {
        #if os(iOS)
        0
        #else
        Self.backColumn
        #endif
    }

    private var accountMenu: some View {
        MailSearchAccountScopeMenu(
            scope: viewModel.scope,
            accounts: viewModel.accounts,
            mailboxes: viewModel.mailboxes,
            scopeLabel: scopeLabel,
            resetScope: {
                viewModel.scope = MailSearchScopeSelection.reset(viewModel.scope)
                focusGeneration &+= 1
            },
            toggleAccount: { accountID in
                toggleAccount(accountID)
                focusGeneration &+= 1
            },
            toggleMailbox: { mailboxID in
                toggleMailbox(mailboxID)
                focusGeneration &+= 1
            }
        )
        .equatable()
    }

    /// How many accounts and mailboxes the scope narrows to.
    private var scopeCount: Int {
        viewModel.scope.accountIDs.count + viewModel.scope.mailboxIDs.count
    }

    private var showsSearchFocus: Bool {
        searchIsFocused || forceSearchFocusAppearance
    }

    private var scopeLabel: String {
        MailSearchPresentation.scopeAccessibilityValue(
            viewModel.scope,
            accounts: viewModel.accounts,
            mailboxes: viewModel.mailboxes
        )
    }

    private var orderedSuggestions: [MailSearchSuggestionSection] {
        MailSearchSuggestions.orderedSections(viewModel.suggestions)
    }

    private var suggestionIDs: [String] {
        MailSearchPresentation.suggestionIDs(
            sections: orderedSuggestions,
            query: viewModel.query,
            canAskMail: askMail != nil
        )
    }

    private var showsSuggestionPopover: Bool {
        showsSearchFocus && !suggestionsDismissed && !orderedSuggestions.isEmpty
    }

    @ViewBuilder
    private var workspaceContent: some View {
        switch viewModel.state {
        case .initial:
            MailSearchTips(insert: requestInsertion, askMail: askMail)
        case .suggesting:
            MailSearchTips(insert: requestInsertion, askMail: nil)
        case .searching(let retainingResults):
            if retainingResults {
                resultList
            } else {
                MailSearchCenteredState {
                    LoadingRow("Searching mail")
                }
            }
        case .results:
            resultList
        case .rebuilding:
            MailSearchCenteredState {
                MailSearchActionState(
                    title: "Search index is rebuilding",
                    detail: "Mail is retained. Search will be available after the local index is ready.",
                    systemImage: "arrow.triangle.2.circlepath",
                    primaryTitle: "Retry",
                    primaryAction: viewModel.retry
                )
            }
        case .empty:
            MailSearchEmptyState(
                insert: requestInsertion,
                askMail: askMail,
                bodySearchNote: viewModel.bodySearchNote,
                openSyncSettings: openSyncSettings
            )
        case .invalid(let message):
            MailSearchCenteredState {
                EmptyState(
                    "Check your search", systemImage: "exclamationmark.triangle", message: message,
                    tint: PlainpostTokens.Palette.statusWarning, size: .compact)
            }
        case .unavailable:
            if viewModel.rows.isEmpty {
                MailSearchCenteredState {
                    MailSearchActionState(
                        title: "Search is unavailable",
                        detail: "Your query is still here. Retry in a moment; mail is retained.",
                        systemImage: "exclamationmark.magnifyingglass",
                        primaryTitle: "Retry",
                        primaryAction: viewModel.retry
                    )
                }
            } else {
                VStack(spacing: PlainpostTokens.Spacing.m) {
                    resultList
                    PlainpostNotice(
                        .warning, message: "More results couldn’t be loaded.",
                        systemImage: "exclamationmark.arrow.triangle.2.circlepath", actionsPlacement: .trailing
                    ) {
                        Button("Retry", action: viewModel.retry)
                            .buttonStyle(.plainpost(.secondary, size: .small))
                    }
                    .padding(.horizontal, PlainpostTokens.Spacing.xxl)
                    .padding(.bottom, PlainpostTokens.Spacing.l)
                }
            }
        }
    }

    private var resultList: some View {
        let hasMore: Bool = {
            if case .results(let value) = viewModel.state { return value }
            return false
        }()
        return MailSearchResultList(
            results: viewModel.rows,
            countLabel: viewModel.resultCountLabel,
            isReplacing: MailSearchPresentation.showsRetainedLoading(in: viewModel.state),
            hasMore: hasMore,
            showsAccount: !MailSearchEffectiveScope.isExactlyOneAccount(
                viewModel.scope,
                mailboxes: viewModel.mailboxes
            ),
            accountDisplayNames: Dictionary(
                viewModel.accounts.map { ($0.id, $0.displayName) },
                uniquingKeysWith: { current, _ in current }
            ),
            mailboxDisplayNames: Dictionary(
                viewModel.mailboxes.map { ($0.id, $0.displayName) },
                uniquingKeysWith: { current, _ in current }
            ),
            selection: $viewModel.selectedHitID,
            loadMore: viewModel.loadNextPageIfNeeded,
            open: { openResult(viewModel.messageToOpen(for: $0)) },
            submit: { submit(origin: .results) },
            isSearchingProvider: viewModel.isSearchingProvider,
            query: viewModel.query,
            askMail: MailSearchPresentation.showsAskMail(in: viewModel.state) ? askMail : nil,
            bodySearchNote: viewModel.bodySearchNote,
            openSyncSettings: openSyncSettings,
            // On the Mac the Refine row sits in the header, with Scope.
            refinements: Self.refinementsInList ? refinements : [],
            refine: applyRefinement
        )
    }

    private var refinements: [MailSearchRefinement] { viewModel.refinements }

    /// The refinements show over results (kept on screen while the next search runs).
    private var showsRefinements: Bool {
        MailContextColumn.searchShowsResults(viewModel.state)
    }

    #if os(macOS)
    private static let refinementsInList = false
    #else
    private static let refinementsInList = true
    #endif

    private func applyRefinement(_ application: MailSearchRefinementApplication) {
        viewModel.applyRefinement(application)
    }

    private func requestInsertion(_ insertion: String) {
        requestInsertion(insertion, replacementRange: nil)
    }

    private func requestInsertion(
        _ insertion: String,
        replacementRange: MailSearchTextRange?
    ) {
        insertionRequest = MailSearchInsertionRequest(
            id: UUID(),
            text: insertion,
            replacementRange: replacementRange
        )
        focusGeneration &+= 1
    }

    private var searchFieldReturnOrigin: MailSearchReturnOrigin {
        #if os(iOS)
        .queryField
        #else
        .results
        #endif
    }

    private func submit(origin: MailSearchReturnOrigin) {
        switch MailSearchPresentation.actionForReturn(
            sections: orderedSuggestions,
            selectedID: selectedSuggestionID,
            isVisible: showsSuggestionPopover,
            hit: viewModel.hitToOpenOnReturn(),
            origin: origin,
            query: viewModel.query,
            canAskMail: askMail != nil
        ) {
        case .applySuggestion(let suggestion):
            applySuggestion(suggestion)
        case .askMail:
            triggerAskMailFromPopover()
        case .openResult(let hit):
            openResult(viewModel.messageToOpen(for: hit))
        case .submitSearch:
            viewModel.submit()
        }
    }

    private func triggerAskMailFromPopover() {
        selectedSuggestionID = nil
        suggestionsDismissed = true
        askMail?()
    }

    private func handleKeyboardCommand(_ command: MailSearchKeyboardCommand) -> Bool {
        if showsSuggestionPopover {
            switch command {
            case .up, .down, .cycleForward, .cycleBackward:
                selectedSuggestionID = MailSearchSuggestionNavigator.move(
                    from: selectedSuggestionID,
                    command: command,
                    ids: suggestionIDs
                )
                return true
            case .dismiss:
                suggestionsDismissed = true
                selectedSuggestionID = nil
                return true
            }
        }
        switch command {
        case .up:
            return viewModel.moveResultSelection(.up)
        case .down:
            return viewModel.moveResultSelection(.down)
        case .cycleForward, .cycleBackward, .dismiss:
            return false
        }
    }

    private func applySuggestion(_ suggestion: MailSearchSuggestionItem) {
        guard let current = viewModel.validatedSuggestionForApplication(suggestion) else {
            selectedSuggestionID = nil
            return
        }
        // Applied at the field's caret (`MailSearchSuggestions.applying`, as the iPhone applies it).
        insertionRequest = MailSearchInsertionRequest(id: UUID(), suggestion: current)
        focusGeneration &+= 1
        selectedSuggestionID = nil
        suggestionsDismissed = true
    }

    private func clearSearch() {
        viewModel.query = ""
        selectedSuggestionID = nil
        suggestionsDismissed = true
        focusGeneration &+= 1
    }

    private func toggleAccount(_ accountID: AccountID) {
        viewModel.scope = MailSearchScopeSelection.togglingAccount(
            accountID,
            in: viewModel.scope
        )
    }

    private func toggleMailbox(_ mailboxID: MailboxID) {
        viewModel.scope = MailSearchScopeSelection.togglingMailbox(
            mailboxID,
            in: viewModel.scope
        )
    }

    private func removeAccount(_ accountID: AccountID) {
        viewModel.scope = MailSearchSelectionScope(
            accountIDs: viewModel.scope.accountIDs.filter { $0 != accountID },
            mailboxIDs: viewModel.scope.mailboxIDs
        )
        focusGeneration &+= 1
    }

    private func removeMailbox(_ mailboxID: MailboxID) {
        viewModel.scope = MailSearchSelectionScope(
            accountIDs: viewModel.scope.accountIDs,
            mailboxIDs: viewModel.scope.mailboxIDs.filter { $0 != mailboxID }
        )
        focusGeneration &+= 1
    }

    private func removeToken(_ token: MailSearchEditableToken) {
        requestInsertion("", replacementRange: token.sourceRange)
    }

    private func accountName(_ accountID: AccountID) -> String {
        viewModel.accounts.first(where: { $0.id == accountID })?.displayName
            ?? accountID.rawValue
    }

    private func mailboxName(_ mailboxID: MailboxID) -> String {
        guard let mailbox = viewModel.mailboxes.first(where: { $0.id == mailboxID }) else {
            return mailboxID.rawValue
        }
        return MailSearchPresentation.mailboxDisplayLabel(
            mailbox,
            accounts: viewModel.accounts
        )
    }
}

private struct MailSearchCenteredState<Content: View>: View {
    @ViewBuilder let content: () -> Content

    var body: some View {
        content()
            .frame(maxWidth: 560)
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .padding(32)
    }
}

/// A scope or filter on the search, as the app's one removable chip (`PlainpostChip`), in the
/// accent while it narrows the results. A click anywhere on it removes it, as before.
private struct MailSearchRemovableChip: View {
    let label: String
    let systemImage: String
    let remove: () -> Void

    var body: some View {
        PlainpostChip(text: label, style: .removable, tint: PlainpostTokens.Palette.accent, systemImage: systemImage, onRemove: remove)
            .frame(minHeight: PlainpostTokens.Metrics.hitTarget)
            .contentShape(Rectangle())
            .onTapGesture(perform: remove)
    }
}

private struct MailSearchSuggestionPopover: View {
    let sections: [MailSearchSuggestionSection]
    let selectedID: String?
    let query: String
    let askMail: (() -> Void)?
    let select: (MailSearchSuggestionItem) -> Void

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                ForEach(sections, id: \.kind.rawValue) { section in
                    SectionHeader(title(for: section.kind))
                        .padding(.horizontal, PlainpostTokens.Spacing.m)
                        .padding(.top, PlainpostTokens.Spacing.s)

                    ForEach(section.items) { item in
                        let highlighted = selectedID == item.id
                        Button { select(item) } label: {
                            // A palette result's row (`PlainpostRow`): the field's ↑↓ highlight
                            // and ↩ on the Mac; the iPhone list's touch row.
                            PlainpostRow(
                                systemImage: symbol(for: section.kind), title: item.title, subtitle: item.detail,
                                style: Self.rowStyle, isSelected: highlighted
                            ) {
                                #if os(macOS)
                                if highlighted { Keycap("↩", on: .overlay) }
                                #endif
                            }
                            #if os(iOS)
                            .padding(.horizontal, PlainpostTokens.Spacing.m)
                            .frame(minHeight: PlainpostTokens.Metrics.hitTarget)
                            #endif
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel("\(item.title), \(item.detail)")
                        .accessibilityIdentifier("search.suggestion.\(item.id)")
                        .accessibilityAddTraits(selectedID == item.id ? .isSelected : [])
                    }
                }
                if let askMail, let title = MailSearchAskMailCard.title(for: query) {
                    let highlighted = selectedID == MailSearchAskMailCard.suggestionID
                    Divider()
                        .padding(.horizontal, PlainpostTokens.Spacing.s)
                        .padding(.top, PlainpostTokens.Spacing.xs)
                    Button(action: askMail) {
                        PlainpostRow(
                            systemImage: "sparkles", title: title,
                            style: Self.rowStyle, isSelected: highlighted
                        ) {
                            #if os(macOS)
                            if highlighted { Keycap("↩", on: .overlay) }
                            #endif
                        }
                        #if os(iOS)
                        .padding(.horizontal, PlainpostTokens.Spacing.m)
                        .frame(minHeight: PlainpostTokens.Metrics.hitTarget)
                        #endif
                    }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("search.suggestion.ask-mail")
                    .accessibilityAddTraits(highlighted ? .isSelected : [])
                }
            }
            .padding(PlainpostTokens.Spacing.s)
        }
        #if os(iOS)
        // Keep live suggestions from swallowing most of the result area on
        // iPhone while the keyboard is open. The list remains scrollable when
        // there are more matches than fit in this compact panel.
        .frame(maxWidth: 720, maxHeight: 144)
        #else
        .frame(maxWidth: SearchFieldLook.inlineMaxWidth, maxHeight: 390)
        #endif
        // The palettes' overlay surface: one recipe for everything floating over the window.
        .plainpostSurface(.overlay, radius: PlainpostTokens.Radius.card)
        .accessibilityLabel("Search suggestions")
    }

    /// The Mac's palette rows; the iPhone's touch rows.
    private static var rowStyle: PlainpostRowStyle {
        #if os(macOS)
        .palette
        #else
        .list
        #endif
    }

    private func title(for kind: MailSearchSuggestionKind) -> String {
        switch kind {
        case .recent: "Recent"
        case .people: "People"
        case .fields: "Fields"
        case .filters: "Filters"
        }
    }

    private func symbol(for kind: MailSearchSuggestionKind) -> String {
        switch kind {
        case .recent: "clock.arrow.circlepath"
        case .people: "person.crop.circle"
        case .fields: "textformat"
        case .filters: "line.3.horizontal.decrease.circle"
        }
    }
}

private struct MailSearchActionState: View {
    let title: String
    let detail: String
    let systemImage: String
    let primaryTitle: String
    let primaryAction: () -> Void

    var body: some View {
        EmptyState(title, systemImage: systemImage, message: detail, tint: MailEmptyStateTint.neutral) {
            Button(primaryTitle, action: primaryAction)
        }
    }
}

/// After search hits (or an empty search): Ask Mail, for what a search can't answer.
/// Shared by Mac (`MailSearchResultList`) and iPhone (`MobileSearchScreen`).
struct MailSearchAskMailCard: View {
    static let suggestionID = "ask-mail"

    let query: String
    let action: () -> Void

    /// "Ask Mail about “<query>”" when `query` has non-whitespace text; nil otherwise.
    static func title(for query: String) -> String? {
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        return "Ask Mail about “\(trimmed)”"
    }

    var body: some View {
        if let title = Self.title(for: query) {
            Button(action: action) {
                Label {
                    Text(title).lineLimit(1)
                } icon: {
                    Image(systemName: "sparkles").foregroundStyle(PlainpostTokens.Palette.accent)
                }
                .font(PlainpostTokens.Typography.body)
                .frame(maxWidth: .infinity, minHeight: Self.minHeight, alignment: .leading)
                .padding(.horizontal, PlainpostTokens.Spacing.m)
                .background(
                    MailSearchRefinementChip.fill,
                    in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous)
                )
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("search.ask-mail")
        }
    }

    #if os(iOS)
    private static let minHeight: CGFloat = 44
    #else
    private static let minHeight: CGFloat = 36
    #endif
}

/// Shared footer note below search results and empty states on both Mac and iPhone: reports what remote
/// search covered and, for partial-history accounts whose server search couldn't complete, offers a link
/// straight to Sync Settings.
struct MailSearchFooterNoteView: View {
    let note: MailSearchBodySearchNote
    var openSyncSettings: (([AccountID]) -> Void)? = nil
    var centered: Bool = false

    var body: some View {
        VStack(alignment: centered ? .center : .leading, spacing: PlainpostTokens.Spacing.xs) {
            Text(note.text)
                .font(.caption)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .multilineTextAlignment(centered ? .center : .leading)
                .accessibilityIdentifier("search.body-search-note")
            if !note.settingsAccountIDs.isEmpty, let openSyncSettings {
                Button(PlainpostSyncCopy.syncSettingsButton) {
                    openSyncSettings(note.settingsAccountIDs)
                }
                .font(.caption.weight(.medium))
                .buttonStyle(.plain)
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .accessibilityIdentifier("search.sync-settings-link")
            }
        }
        .frame(maxWidth: .infinity, alignment: centered ? .center : .leading)
    }
}

private struct MailSearchEmptyState: View {
    let insert: (String) -> Void
    let askMail: (() -> Void)?
    let bodySearchNote: MailSearchBodySearchNote?
    let openSyncSettings: (([AccountID]) -> Void)?

    var body: some View {
        ScrollView {
            // The empty state, then the examples at the page's width (an empty state's text
            // column would squeeze their grid to one column).
            VStack(spacing: PlainpostTokens.Spacing.xl) {
                EmptyState(
                    "No matching emails",
                    systemImage: "magnifyingglass",
                    message: "Change a clause or try a narrower field from the shared search syntax.",
                    tint: MailEmptyStateTint.neutral
                ) {
                    if let bodySearchNote {
                        MailSearchFooterNoteView(
                            note: bodySearchNote,
                            openSyncSettings: openSyncSettings,
                            centered: true
                        )
                    }
                }
                .fixedSize(horizontal: false, vertical: true)
                MailSearchExampleButtons(insert: insert)
                if let askMail {
                    Button("Try Ask Mail", systemImage: "sparkles", action: askMail)
                        .buttonStyle(.plainpost(.primary))
                }
            }
            .frame(maxWidth: 700)
            .padding(PlainpostTokens.Spacing.xxl + PlainpostTokens.Spacing.l)
            .frame(maxWidth: .infinity)
        }
    }
}

private struct MailSearchExampleButtons: View {
    let insert: (String) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text("Try a field or filter")
                .font(.headline)
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 210), spacing: 10)], spacing: 10) {
                ForEach(MailSearchPresentation.examples.prefix(8), id: \.insertion) { tip in
                    Button { insert(tip.insertion) } label: {
                        HStack(spacing: PlainpostTokens.Spacing.s) {
                            Image(systemName: tip.systemImage)
                                .foregroundStyle(tip.tint)
                                .accessibilityHidden(true)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(tip.insertion)
                                    .font(.callout.weight(.semibold))
                                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                                Text(tip.description)
                                    .font(.caption)
                                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                                    #if os(macOS)
                                    .lineLimit(1)
                                    #endif
                            }
                            Spacer()
                        }
                        .padding(.horizontal, 11)
                        .frame(minHeight: 48)
                        .background(PlainpostTokens.Palette.softFill.opacity(0.55), in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
                        .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control).stroke(PlainpostTokens.Palette.hairline))
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(MailSearchPresentation.tipAccessibilityLabel(tip))
                    .accessibilityHint(tip.description)
                }
            }
        }
    }
}

struct MailSearchTips: View {
    let insert: (String) -> Void
    let askMail: (() -> Void)?

    var body: some View {
        GeometryReader { proxy in
            let columnCount = Self.tipColumnCount(for: proxy.size.width)
            let columns = MailSearchPresentation.tipColumns(
                MailSearchTip.reference,
                count: columnCount
            )
            ScrollView(.vertical) {
                VStack(alignment: .leading, spacing: 34) {
                    VStack(alignment: .leading, spacing: 7) {
                        Text("Search your mail")
                            .font(PlainpostTokens.Typography.pageTitle)
                        Text("Use plain words, phrases, or local field filters. Conversations are grouped by default.")
                            .font(.callout)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }

                    HStack(alignment: .top, spacing: 34) {
                        ForEach(columns.indices, id: \.self) { columnIndex in
                            VStack(alignment: .leading, spacing: 18) {
                                ForEach(columns[columnIndex].indices, id: \.self) { tipIndex in
                                    let tip = columns[columnIndex][tipIndex]
                                    MailSearchTipButton(tip: tip) {
                                        insert(tip.insertion)
                                    }
                                }
                            }
                            .frame(maxWidth: .infinity, alignment: .topLeading)
                        }
                    }

                    HStack(alignment: .top, spacing: 12) {
                        Image(systemName: "person.2.badge.gearshape")
                            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.l, weight: .semibold))
                            .foregroundStyle(PlainpostTokens.Palette.accent)
                            .frame(width: 20)
                            .accessibilityHidden(true)
                        Text("Combine keywords for better results. For example, from:alex has:attachment")
                            .font(.callout)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    .accessibilityElement(children: .combine)

                    if let askMail {
                        askMailLayout {
                            VStack(alignment: .leading, spacing: 4) {
                                Text("Need a synthesized answer?")
                                    .font(.callout.weight(.semibold))
                                Text("Ask Mail is separate from deterministic local search.")
                                    .font(.caption)
                                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            }
                            #if os(macOS)
                            Spacer()
                            #endif
                            Button("Try Ask Mail", systemImage: "sparkles", action: askMail)
                                .buttonStyle(.plainpost(.primary))
                        }
                        .padding(PlainpostTokens.Spacing.l)
                        .background(PlainpostTokens.Palette.cardFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.panel))
                        .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.panel).stroke(PlainpostTokens.Palette.hairline))
                    }
                }
                .padding(.horizontal, contentInset)
                .padding(.top, 30)
                .padding(.bottom, 48)
                .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
    }

    static func tipColumnCount(for width: CGFloat) -> Int {
        #if os(iOS)
        1
        #else
        width >= 1_100 ? 4 : 2
        #endif
    }

    private var contentInset: CGFloat {
        #if os(iOS)
        16
        #else
        84
        #endif
    }

    private var askMailLayout: AnyLayout {
        #if os(iOS)
        AnyLayout(VStackLayout(alignment: .leading, spacing: 12))
        #else
        AnyLayout(HStackLayout())
        #endif
    }
}

private struct MailSearchTipButton: View {
    let tip: MailSearchTip
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(alignment: .top, spacing: 11) {
                Image(systemName: tip.systemImage)
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .semibold))
                    .foregroundStyle(tip.tint)
                    .frame(width: 20, height: 20)
                    .accessibilityHidden(true)

                VStack(alignment: .leading, spacing: 3) {
                    Text(tip.insertion)
                        .font(PlainpostTokens.Typography.panelTitle)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    Text(tip.description)
                        .font(.callout)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
                Spacer(minLength: 0)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(Text(MailSearchPresentation.tipAccessibilityLabel(tip)))
        .accessibilityHint(tip.description)
    }
}

/// Conversations / Messages, in the inbox header's tab language: the chosen one on a grey pill.
struct MailSearchModeSwitch: View {
    @Binding var mode: MailSearchMode

    /// The header's control height and corners, shared with the Scope menu beside it.
    static let height: CGFloat = PlainpostSegmentedMetrics.height
    static let radius: CGFloat = PlainpostSegmentedMetrics.radius
    static let shape = RoundedRectangle(cornerRadius: radius, style: .continuous)

    var body: some View {
        // The app's one segmented control (`PlainpostSegmentedControl`).
        PlainpostSegmentedControl(
            options: [MailSearchMode.conversations, .messages], selection: $mode, height: Self.height,
            title: { $0 == .conversations ? "Conversations" : "Messages" }
        )
        .fixedSize()
        .accessibilityLabel("Search result type")
        .accessibilityValue(mode == .conversations ? "Conversations" : "Messages")
    }
}

/// Isolated scope menu for search: equatable on scope/accounts/mailboxes so streaming results
/// don't rebuild an open Scope menu.
private struct MailSearchAccountScopeMenu: View, Equatable {
    let scope: MailSearchSelectionScope
    let accounts: [MailSearchAccount]
    let mailboxes: [MailSearchMailbox]
    let scopeLabel: String
    let resetScope: () -> Void
    let toggleAccount: (AccountID) -> Void
    let toggleMailbox: (MailboxID) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.scope == rhs.scope
            && lhs.accounts == rhs.accounts
            && lhs.mailboxes == rhs.mailboxes
            && lhs.scopeLabel == rhs.scopeLabel
    }

    private var scopeCount: Int {
        scope.accountIDs.count + scope.mailboxIDs.count
    }

    var body: some View {
        Menu {
            Button(action: resetScope) {
                if MailSearchScopeSelection.isAll(scope) {
                    Label("All accounts and mailboxes", systemImage: "checkmark")
                } else {
                    Text("All accounts and mailboxes")
                }
            }

            if !accounts.isEmpty {
                Section("Accounts") {
                    ForEach(accounts) { account in
                        Button {
                            toggleAccount(account.id)
                        } label: {
                            if scope.accountIDs.contains(account.id) {
                                Label(account.displayName, systemImage: "checkmark")
                            } else {
                                Text(account.displayName)
                            }
                        }
                        .accessibilityLabel(Text(MailSearchPresentation.accountAccessibilityLabel(account)))
                    }
                }
            }

            if !mailboxes.isEmpty {
                Section("Mailboxes") {
                    ForEach(mailboxes) { mailbox in
                        Button {
                            toggleMailbox(mailbox.id)
                        } label: {
                            let label = MailSearchPresentation.mailboxDisplayLabel(mailbox, accounts: accounts)
                            if scope.mailboxIDs.contains(mailbox.id) {
                                Label(label, systemImage: "checkmark")
                            } else {
                                Text(label)
                            }
                        }
                        .accessibilityLabel(Text(MailSearchPresentation.mailboxAccessibilityLabel(
                            mailbox,
                            accounts: accounts
                        )))
                    }
                }
            }
        } label: {
            #if os(macOS)
            // A Refine chip with a pop-up's chevron, in the accent while it narrows the search.
            MailSearchRefinementChip.chipLabel(
                systemImage: "tray.2",
                title: MailSearchPresentation.scopeChipTitle(
                    scope, accounts: accounts, mailboxes: mailboxes
                ),
                menu: true,
                isOn: !MailSearchScopeSelection.isAll(scope)
            )
            #else
            HStack(spacing: 6) {
                Text(MailSearchScopeSelection.isAll(scope) ? "Scope" : "Scope · \(scopeCount)")
                    .lineLimit(1)
                Image(systemName: "chevron.up.chevron.down")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                    .accessibilityHidden(true)
            }
            .font(PlainpostTokens.Typography.caption.weight(.medium))
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .padding(.horizontal, 10)
            .frame(minHeight: 26)
            .contentShape(Rectangle())
            #endif
        }
        .menuIndicator(.hidden)
        .fixedSize()
        .buttonStyle(.plain)
        .help("Choose accounts and mailboxes to search")
        .accessibilityLabel("Search scope")
        .accessibilityValue(scopeLabel)
    }
}

#if os(iOS)
/// Conversations or Messages as the first chip of the iPhone's refine row: a menu of the two,
/// in the refinements' own chip.
struct MailSearchModeChip: View {
    @Binding var mode: MailSearchMode

    static func title(_ mode: MailSearchMode) -> String { mode == .conversations ? "Conversations" : "Messages" }
    static func systemImage(_ mode: MailSearchMode) -> String {
        mode == .conversations ? "bubble.left.and.bubble.right" : "envelope"
    }

    var body: some View {
        MailSearchModeMenu(mode: mode, setMode: { mode = $0 })
            .equatable()
    }
}

private struct MailSearchModeMenu: View, Equatable {
    let mode: MailSearchMode
    let setMode: (MailSearchMode) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.mode == rhs.mode
    }

    var body: some View {
        Menu {
            Picker("Result type", selection: Binding(get: { mode }, set: setMode)) {
                ForEach([MailSearchMode.conversations, .messages], id: \.self) { option in
                    Label(MailSearchModeChip.title(option), systemImage: MailSearchModeChip.systemImage(option)).tag(option)
                }
            }
        } label: {
            MailSearchRefinementChip.chipLabel(
                systemImage: MailSearchModeChip.systemImage(mode),
                title: MailSearchModeChip.title(mode),
                menu: true
            )
        }
        .menuIndicator(.hidden)
        .buttonStyle(.plain)
        .fixedSize()
        .accessibilityLabel("Search result type")
        .accessibilityValue(MailSearchModeChip.title(mode))
        .accessibilityIdentifier("search.mode")
    }
}
#endif

/// A search hit as a mail list row reads: the sender's name (never a bare address), the subject
/// once, then the matching text with its matches marked, and the date. When the match is the
/// subject itself, the subject carries the marks and no snippet repeats it.
struct MailSearchResultRowPresentation: Equatable {
    /// The sender column: on the Mac the mail list's fixed 150 pt, so a result's subject starts
    /// where an inbox row's does.
    static var senderColumnWidth: CGFloat {
        #if os(macOS)
        MailboxListMetrics.wide.senderColumnWidth ?? 150
        #else
        MailboxListMetrics.wide.senderColumnWidth ?? 220
        #endif
    }

    let senderAddress: String
    let senderName: String
    let subject: [MailSearchTextRun]
    let snippet: [MailSearchTextRun]
    let dateLabel: String
    let isUnread: Bool
    let isFlagged: Bool
    /// The conversation's message count, when it has more than one.
    let threadCount: Int?
    let hasAttachments: Bool

    /// "Swiss Post, Parcel update", as a mailbox row reads.
    var accessibilityLabel: String {
        MailRowText(
            sender: senderAddress,
            senderDisplayName: senderName,
            subject: subject.map(\.text).joined(),
            preview: ""
        ).accessibilityLabel
    }

    /// Unread, starred, and attachment state for VoiceOver.
    var accessibilityValue: String {
        var parts: [String] = []
        if isUnread { parts.append("Unread") }
        if isFlagged { parts.append("Starred") }
        if hasAttachments { parts.append("Has attachment") }
        return parts.joined(separator: ", ")
    }

    static func make(
        _ hit: MailSearchHit,
        now: Date = Date(),
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> Self {
        switch hit {
        case .conversation(let conversation):
            let address = conversation.bestMatchSender?.rawValue
                ?? conversation.participants.first(where: Self.isAddress)
                ?? conversation.participants.first
                ?? ""
            let name = conversation.bestMatchSenderDisplayName
                ?? (conversation.bestMatchSender == nil
                    ? conversation.participants.first { !Self.isAddress($0) }
                    : nil)
            let text = Self.subjectAndSnippet(
                subject: conversation.subject, subjectSnippet: conversation.subjectSnippet, snippet: conversation.snippet
            )
            return Self(
                senderAddress: address,
                senderName: MailSenderIdentity(sender: address, displayName: name).displayName,
                subject: text.subject,
                snippet: text.snippet,
                dateLabel: MailTimestampFormatter.inboxLabel(
                    for: conversation.latestActivity, now: now, calendar: calendar, locale: locale
                ),
                isUnread: conversation.unreadMessageCount > 0,
                isFlagged: false,
                threadCount: Self.threadCount(conversation),
                hasAttachments: conversation.hasAttachments
            )
        case .message(let message):
            let text = Self.subjectAndSnippet(
                subject: message.subject, subjectSnippet: message.subjectSnippet, snippet: message.snippet
            )
            return Self(
                senderAddress: message.sender.rawValue,
                senderName: MailSenderIdentity(
                    sender: message.sender.rawValue, displayName: message.senderDisplayName
                ).displayName,
                subject: text.subject,
                snippet: text.snippet,
                dateLabel: MailTimestampFormatter.inboxLabel(
                    for: message.sentAt, now: now, calendar: calendar, locale: locale
                ),
                isUnread: message.isUnread,
                isFlagged: message.isFlagged,
                threadCount: nil,
                hasAttachments: message.hasAttachments
            )
        }
    }

    /// The count chip, as the mail list's: the conversation's messages outside Sent (what Inbox
    /// lists of it), or all of them when every one is yours; none for a single message.
    static func threadCount(_ conversation: MailConversationSearchHit) -> Int? {
        let received = conversation.receivedMessageCount ?? conversation.totalMessageCount
        let count = received > 0 ? received : conversation.totalMessageCount
        return count > 1 ? count : nil
    }

    private static func isAddress(_ value: String) -> Bool {
        value.contains("@")
    }

    /// The subject, its matches marked when the source marked them (`subjectSnippet`, used
    /// only when it is the whole subject), then the context snippet unless it repeats it.
    static func subjectAndSnippet(
        subject: String, subjectSnippet: MailSearchSnippet? = nil, snippet: MailSearchSnippet
    ) -> (subject: [MailSearchTextRun], snippet: [MailSearchTextRun]) {
        let trimmedSubject = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        let trimmedSnippet = snippet.text.trimmingCharacters(in: .whitespacesAndNewlines)
        if let subjectSnippet, !trimmedSubject.isEmpty,
           subjectSnippet.text.trimmingCharacters(in: .whitespacesAndNewlines) == trimmedSubject {
            let repeats = trimmedSnippet.isEmpty
                || trimmedSnippet.compare(trimmedSubject, options: [.caseInsensitive]) == .orderedSame
            return (
                MailSearchPresentation.highlightedRuns(for: subjectSnippet),
                repeats ? [] : MailSearchPresentation.highlightedRuns(for: snippet)
            )
        }
        return plainSubjectAndSnippet(subject: subject, snippet: snippet)
    }

    private static func plainSubjectAndSnippet(
        subject: String, snippet: MailSearchSnippet
    ) -> (subject: [MailSearchTextRun], snippet: [MailSearchTextRun]) {
        let trimmedSubject = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        let trimmedSnippet = snippet.text.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmedSubject.isEmpty {
            let fallback = [MailSearchTextRun(text: "(No subject)", isHighlighted: false)]
            return (fallback, trimmedSnippet.isEmpty ? [] : MailSearchPresentation.highlightedRuns(for: snippet))
        }
        if trimmedSnippet.compare(trimmedSubject, options: [.caseInsensitive]) == .orderedSame {
            return (MailSearchPresentation.highlightedRuns(for: snippet), [])
        }
        return (
            [MailSearchTextRun(text: subject, isHighlighted: false)],
            trimmedSnippet.isEmpty ? [] : MailSearchPresentation.highlightedRuns(for: snippet)
        )
    }
}

struct MailSearchResultList: View {
    let results: [MailSearchHit]
    /// "1 conversation", "20+ messages" (`MailSearchViewModel.resultCountLabel`).
    let countLabel: String
    let isReplacing: Bool
    let hasMore: Bool
    let showsAccount: Bool
    let accountDisplayNames: [AccountID: String]
    let mailboxDisplayNames: [MailboxID: String]
    @Binding var selection: String?
    let loadMore: (String) -> Void
    let open: (MailSearchHit) -> Void
    let submit: () -> Void
    var isSearchingProvider: Bool = false
    /// The query shown in the Ask Mail escalation card after results, when Ask Mail is available.
    var query: String = ""
    var askMail: (() -> Void)? = nil
    /// Whether the search looked inside messages or older server mail (`MailSearchBodySearchNote`), as the last row.
    var bodySearchNote: MailSearchBodySearchNote? = nil
    var openSyncSettings: (([AccountID]) -> Void)? = nil
    /// Quiet refinement chips above the results (`MailSearchRefinements`).
    var refinements: [MailSearchRefinement] = []
    var refine: (MailSearchRefinementApplication) -> Void = { _ in }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            // The filters first, directly under the search field: they stay put as results
            // come and go, and read as the way to narrow what follows.
            if !refinements.isEmpty {
                MailSearchRefinementRow(refinements: refinements, apply: refine)
                    .padding(.leading, Self.headerInset)
                    .padding(.trailing, 14)
                    .padding(.top, 6)
                    .padding(.bottom, PlainpostTokens.Spacing.xxs)
            }
            HStack(spacing: PlainpostTokens.Spacing.s) {
                Text(countLabel)
                    #if os(macOS)
                    // A quiet section label, as the mail list's date headers ("Today"): a count,
                    // not a heading.
                    .font(PlainpostTokens.Typography.footnote.weight(.medium))
                    .foregroundStyle(MailListDateHeaderMetrics.color)
                    #else
                    .font(PlainpostTokens.Typography.sectionHeader)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    #endif
                    .monospacedDigit()
                    .accessibilityIdentifier("search.result-count")
                if isReplacing {
                    ProgressView()
                        .controlSize(.small)
                        .accessibilityLabel("Updating search results. Previous results remain visible.")
                }
                Spacer()
            }
            .padding(.leading, Self.headerInset)
            .padding(.trailing, 14)
            #if os(macOS)
            // A steady height, whether or not the spinner shows.
            .frame(height: 18)
            .padding(.top, 10)
            .padding(.bottom, PlainpostTokens.Spacing.xs)
            #else
            .frame(height: 28)
            #endif

            List(selection: $selection) {
                ForEach(Array(results.enumerated()), id: \.element.id) { index, result in
                    MailSearchResultRow(
                        result: result,
                        showsAccount: showsAccount,
                        accountDisplayNames: accountDisplayNames,
                        mailboxDisplayNames: mailboxDisplayNames,
                        selected: selection == result.id,
                        position: index + 1,
                        loadedCount: results.count
                    )
                    .tag(result.id)
                    .accessibilityIdentifier("search.result.\(result.id)")
                    .listRowInsets(Self.rowInsets)
                    .listRowSeparator(.hidden)
                    .listRowBackground(Color.clear)
                    .onTapGesture(count: Self.openTapCount) { open(result) }
                    #if os(iOS)
                    .accessibilityAction { open(result) }
                    #endif
                    .onAppear { loadMore(result.id) }
                }

                if hasMore {
                    LoadingRow(isSearchingProvider ? PlainpostSyncCopy.searchingMoreMessages : "Loading more results")
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, PlainpostTokens.Spacing.m)
                        .listRowSeparator(.hidden)
                        .listRowBackground(Color.clear)
                        .selectionDisabled()
                        .accessibilityIdentifier(isSearchingProvider ? "search.searching-older" : "search.loading-more")
                        .onAppear {
                            if let last = results.last { loadMore(last.id) }
                        }
                }

                if let askMail, MailSearchAskMailCard.title(for: query) != nil {
                    MailSearchAskMailCard(query: query, action: askMail)
                        #if os(macOS)
                        // Inside AppKit's `.plain` List cell (which already applies `MacMailRowNativePainter.rowInset`),
                        // align with `MailSearchResultRow`'s sender column and trailing content edge.
                        .padding(.leading, MailListDateHeaderMetrics.leadingInset)
                        .padding(.trailing, MailboxListMetrics.horizontalPadding)
                        .padding(.top, PlainpostTokens.Spacing.m)
                        .frame(maxWidth: MailboxListMetrics.maxRowWidth, alignment: .leading)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        #else
                        .padding(.horizontal, 16)
                        .padding(.top, PlainpostTokens.Spacing.l)
                        #endif
                        .listRowInsets(EdgeInsets())
                        .listRowSeparator(.hidden)
                        .listRowBackground(Color.clear)
                        .selectionDisabled()
                }

                if let bodySearchNote {
                    MailSearchFooterNoteView(
                        note: bodySearchNote,
                        openSyncSettings: openSyncSettings,
                        centered: true
                    )
                    .padding(.vertical, 10)
                    .listRowSeparator(.hidden)
                    .listRowBackground(Color.clear)
                    .selectionDisabled()
                }
            }
            .listStyle(.plain)
            .scrollContentBackground(.hidden)
            .accessibilityIdentifier("search.results")
            #if os(macOS)
            // The row's accent fill and bar are the selection, as in the mail list.
            .hidesNativeSelectionHighlight()
            #endif
            .onKeyPress(.return) {
                submit()
                return .handled
            }
        }
    }

    /// The count line starts where the rows' senders do, as the mail list's date headers
    /// ("Today") do: the list row's inset, then the row's read-dot gutter.
    static var headerInset: CGFloat {
        #if os(iOS)
        16
        #else
        MacMailRowNativePainter.rowInset + MailListDateHeaderMetrics.leadingInset
        #endif
    }

    private static var rowInsets: EdgeInsets {
        #if os(iOS)
        EdgeInsets(top: 3, leading: 12, bottom: 3, trailing: 12)
        #else
        EdgeInsets()
        #endif
    }

    private static var openTapCount: Int {
        #if os(iOS)
        1
        #else
        2
        #endif
    }
}

/// One hit in the mail list's row grammar (`MailboxListMetrics.wide`): unread dot, sender
/// column (no avatar on the Mac), subject then the marked snippet on one line, and a trailing
/// cluster.
private struct MailSearchResultRow: View {
    let result: MailSearchHit
    let showsAccount: Bool
    let accountDisplayNames: [AccountID: String]
    let mailboxDisplayNames: [MailboxID: String]
    let selected: Bool
    let position: Int
    let loadedCount: Int

    private var metrics: MailboxListMetrics { .wide }

    var body: some View {
        let row = MailSearchResultRowPresentation.make(result)
        HStack(spacing: Self.spacing) {
            leadingIdentity(row)
            // The sender and the thread's count after it, as the inbox row sets them.
            MailRowSenderLabel(name: row.senderName, count: row.threadCount, isUnread: row.isUnread)
                .frame(width: MailSearchResultRowPresentation.senderColumnWidth, alignment: .leading)
            #if os(macOS)
            // The gap as a view of its own: a trailing padding on the sender came out as none in
            // the search list's rows.
            Color.clear
                .frame(width: MailboxListMetrics.senderSubjectGap, height: 1)
                .accessibilityHidden(true)
            #endif
            MailSearchHighlightedLine(
                subject: row.subject, snippet: row.snippet,
                subjectWeight: row.isUnread ? MailboxRowLines.unreadSubjectWeight : MailboxRowLines.readSubjectWeight,
                subjectColor: MailboxRowStyle.subjectColor(unread: row.isUnread),
                snippetColor: MailboxRowStyle.previewColor(unread: row.isUnread)
            )
            .frame(maxWidth: .infinity, alignment: .leading)
            #if os(macOS)
            // The snippet runs to 8 pt before the clip or the star's lane, as a list row's preview does.
            .padding(.trailing, MailboxListMetrics.chipSlotGap)
            #endif
            trailing(row)
        }
        .padding(.leading, MailboxListMetrics.leadingPadding)
        .padding(.trailing, MailboxListMetrics.horizontalPadding)
        .frame(height: metrics.fixedRowHeight)
        #if os(macOS)
        // The inbox row's neutral selection under the accent bar, and its quieter hover.
        .listRowChrome(selected: selected)
        #else
        .background {
            if selected { PlainpostTokens.Palette.selectionFill }
        }
        .overlay(alignment: .leading) {
            if selected {
                PlainpostTokens.Palette.selectionBar
                    .frame(width: PlainpostTokens.Shell.selectionBarWidth)
            }
        }
        #endif
        #if os(macOS)
        // Capped as the inbox's rows are (`MailboxListMetrics.maxRowWidth`), so the time sits
        // near the text; at wide widths the context column beside search ends them first.
        .frame(maxWidth: MailboxListMetrics.maxRowWidth, alignment: .leading)
        .frame(maxWidth: .infinity, alignment: .leading)
        #endif
        .contentShape(Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(accessibility.label)
        .accessibilityValue(accessibility.value)
        #if os(iOS)
        .accessibilityHint("Result \(position) of \(loadedCount) loaded. Opens this email.")
        #else
        .accessibilityHint("Result \(position) of \(loadedCount) loaded. Return opens this email.")
        #endif
        .accessibilityAddTraits(selected ? .isSelected : [])
        .help(showsAccount ? accountDisplayName : "")
    }

    /// Between the row's parts; on the Mac the dot's gutter and the sender column carry their
    /// own space, as in the mail list.
    #if os(macOS)
    private static let spacing: CGFloat = 0
    #else
    private static let spacing: CGFloat = MailboxListMetrics.contentSpacing
    #endif

    /// The read dot's gutter, as the mail list's row draws it; no avatar.
    @ViewBuilder
    private func leadingIdentity(_ row: MailSearchResultRowPresentation) -> some View {
        #if os(macOS)
        MailboxUnreadDot(isUnread: row.isUnread)
        Color.clear
            .frame(width: MailboxListMetrics.unreadGutterSpacing, height: 1)
            .accessibilityHidden(true)
        #else
        Circle()
            .fill(row.isUnread ? PlainpostTokens.Palette.accent : Color.clear)
            .frame(width: MailboxListMetrics.unreadDotDiameter, height: MailboxListMetrics.unreadDotDiameter)
            .accessibilityHidden(true)
        #endif
    }

    /// The attachment's clip, then the mail list's lanes: the star's lane and the time's, so a
    /// result's star and time sit where an inbox row's do (its count is beside the sender). The
    /// account is in the row's tooltip and accessibility label, not a dot (it read as a second,
    /// pink unread mark).
    private func trailing(_ row: MailSearchResultRowPresentation) -> some View {
        #if os(macOS)
        // The clip where an inbox row's chips end (only when there is one), then the lanes: a
        // result's star and time sit where an inbox row's do, and its snippet runs on to them.
        HStack(spacing: MailboxListMetrics.chipSlotGap) {
            if row.hasAttachments {
                Image(systemName: "paperclip")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .fixedSize()
                    .accessibilityHidden(true)
            }
            MailboxRowStateLanes(isFlagged: row.isFlagged, dateLabel: row.dateLabel)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .lineLimit(1)
        }
        .fixedSize()
        #else
        HStack(spacing: MailboxRowStyle.clusterSpacing) {
            if row.hasAttachments {
                Image(systemName: "paperclip")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityHidden(true)
            }
            MailboxRowStateLanes(isFlagged: row.isFlagged, dateLabel: row.dateLabel)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .lineLimit(1)
        }
        .fixedSize()
        #endif
    }

    private var accessibility: MailSearchResultAccessibility {
        MailSearchPresentation.resultAccessibility(
            for: result,
            showsAccount: showsAccount,
            accountDisplayNames: accountDisplayNames,
            mailboxDisplayNames: mailboxDisplayNames
        )
    }

    private var accountDisplayName: String {
        MailSearchPresentation.resultAccountDisplayName(
            accountID,
            accountDisplayNames: accountDisplayNames
        )
    }

    private var accountID: AccountID {
        switch result {
        case .message(let hit): hit.accountID
        case .conversation(let hit): hit.accountID
        }
    }
}

/// Subject (primary) then snippet (secondary) as one truncating line; each match sits on a
/// tinted background, not just bold.
private struct MailSearchHighlightedLine: View {
    let subject: [MailSearchTextRun]
    let snippet: [MailSearchTextRun]
    let subjectWeight: Font.Weight
    var subjectColor: Color = PlainpostTokens.Palette.primaryText
    var snippetColor: Color = PlainpostTokens.Palette.secondaryText

    var body: some View {
        line
            .font(PlainpostTokens.Typography.body)
            .lineLimit(1)
            .textRenderer(MailSearchMatchRenderer(fill: MailSearchMatchRenderer.matchFill))
            .accessibilityLabel(plainText)
    }

    private var plainText: String {
        (subject + snippet).map(\.text).joined()
    }

    private var line: Text {
        let subjectText = MailSearchMatchRenderer.text(subject, weight: subjectWeight, color: subjectColor)
        if snippet.isEmpty { return subjectText }
        let snippetText = MailSearchMatchRenderer.text(snippet, weight: .regular, color: snippetColor)
        return Text("\(subjectText)\(Text(verbatim: "  "))\(snippetText)")
    }
}

/// Marks a search match in a line of text, for `MailSearchMatchRenderer`.
struct MailSearchMatchAttribute: TextAttribute {}

/// Draws each marked match on a soft rounded mark (3 pt corners, 2 pt of padding each side),
/// under the text.
struct MailSearchMatchRenderer: TextRenderer {
    /// A warm amber mark (25%) under primary semibold text: the eye finds it at once, and it
    /// never reads as the blue of a selection, nor disappears on the selected row's fill.
    static let matchFill = PlainpostTokens.Palette.dynamic(
        light: 0xF5B400, dark: 0xFACC15, lightAlpha: 0.32, darkAlpha: 0.25
    )

    let fill: Color

    /// `runs` as one `Text`, each match semibold in the primary colour and marked for this renderer.
    static func text(_ runs: [MailSearchTextRun], weight: Font.Weight = .regular, color: Color) -> Text {
        runs.reduce(Text(verbatim: "")) { value, run in
            let segment = Text(verbatim: run.text)
                .fontWeight(run.isHighlighted ? .semibold : weight)
                .foregroundStyle(run.isHighlighted ? PlainpostTokens.Palette.primaryText : color)
            return Text("\(value)\(run.isHighlighted ? segment.customAttribute(MailSearchMatchAttribute()) : segment)")
        }
    }
    static let cornerRadius: CGFloat = PlainpostTokens.Radius.tag
    /// How far the mark reaches past the match's glyphs on each side: into the word space
    /// beside it, so the match isn't cut hard at its first and last letter.
    static let horizontalOutset: CGFloat = 2

    func draw(layout: Text.Layout, in context: inout GraphicsContext) {
        for line in layout {
            for run in line where run[MailSearchMatchAttribute.self] != nil {
                let rect = run.typographicBounds.rect.insetBy(dx: -Self.horizontalOutset, dy: 0)
                context.fill(
                    RoundedRectangle(cornerRadius: Self.cornerRadius, style: .continuous).path(in: rect),
                    with: .color(fill)
                )
            }
            context.draw(line)
        }
    }
}

