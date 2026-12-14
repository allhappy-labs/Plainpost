import Foundation
import PlainpostAI
import PlainpostCore
import SwiftUI

/// Whether to offer Translate in the AI bar, and into what: when the recipients' country domains
/// (".de", ".fr"…) point to a language that isn't the person's own, and Translate offers it.
enum ComposeAITranslateSuggestion {
    /// Country-code top-level domains and the language mail there is most likely in.
    static let languageByCountryDomain: [String: String] = [
        "de": "de", "at": "de", "ch": "de", "li": "de",
        "fr": "fr", "be": "fr", "lu": "fr", "mc": "fr",
        "es": "es", "mx": "es", "ar": "es", "co": "es", "cl": "es", "pe": "es", "uy": "es", "ve": "es",
        "ua": "uk", "ru": "ru", "by": "ru", "kz": "ru",
        "it": "it", "sm": "it",
        "nl": "nl",
        "pl": "pl",
        "pt": "pt", "br": "pt", "ao": "pt", "mz": "pt",
        "jp": "ja", "kr": "ko", "cn": "zh", "tw": "zh", "hk": "zh",
        "se": "sv", "no": "nb", "dk": "da", "fi": "fi",
        "cz": "cs", "sk": "sk", "hu": "hu", "ro": "ro", "bg": "bg", "gr": "el", "tr": "tr",
        "il": "he", "sa": "ar", "ae": "ar", "eg": "ar", "vn": "vi", "th": "th", "id": "id",
    ]

    /// The language for one address's domain, or nil (a generic domain like .com, or unknown).
    static func language(forAddress address: String) -> String? {
        let bare = TemplateRecipientList.address(address).lowercased()
        guard let at = bare.lastIndex(of: "@") else { return nil }
        let domain = bare[bare.index(after: at)...].trimmingCharacters(in: CharacterSet(charactersIn: ". >"))
        guard let tld = domain.split(separator: ".").last else { return nil }
        return languageByCountryDomain[String(tld)]
    }

    /// The language to offer: the one most recipients' domains point to (the first such on a
    /// tie), when it is none of `userLanguages` and `options` has it.
    static func suggestion(
        recipients: [String],
        userLanguages: Set<String>,
        options: [TranslationLanguageOption]
    ) -> TranslationLanguageOption? {
        var counts: [String: Int] = [:]
        var order: [String] = []
        for recipient in recipients {
            guard let language = language(forAddress: recipient) else { continue }
            if counts[language] == nil { order.append(language) }
            counts[language, default: 0] += 1
        }
        let top = counts.values.max()
        guard let winner = order.first(where: { counts[$0] == top }) else { return nil }
        guard !userLanguages.contains(winner) else { return nil }
        return options.first { $0.id == winner }
    }

    /// The person's own languages: Translate's Settings language (first of the options) and the
    /// device's.
    static func userLanguages(options: [TranslationLanguageOption], locale: Locale = .current) -> Set<String> {
        var languages = Set<String>()
        if let settings = options.first?.id { languages.insert(settings) }
        if let device = locale.language.languageCode?.identifier { languages.insert(device) }
        return languages
    }
}

/// The ✦ AI bar, after Superhuman's: quick actions as quiet outlined capsules (Finish it,
/// Shorter, More formal, Fix grammar, and Translate when the recipients write another
/// language), over a raised pill holding ✕, the prompt, and ✓ in the accent. What AI writes
/// appears as grey ghost text in the body; the pill then offers ✕ Undo and ✓ Keep. Nothing is
/// sent by itself. iPhone shows it above the keyboard, the Mac and iPad in a popover. Hidden
/// entirely when AI is.
struct ComposeAIBar: View {
    @ObservedObject var model: ComposeAIMenuModel
    /// ✕ with nothing waiting: hides the bar. Nil leaves ✕ out (the Mac's popover closes itself).
    var close: (() -> Void)? = nil
    /// Apple's Writing Tools, offered at the end of More (the Mac's popover).
    var writingTools: ComposeAIBarWritingTools? = nil
    @State private var prompt = ""
    @FocusState private var isPromptFocused: Bool

    var body: some View {
        if model.isVisible {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                if model.ghost != nil {
                    ComposeAIGhostControls(model: model)
                } else {
                    chips
                    promptPill
                }
            }
            .padding(.vertical, PlainpostTokens.Spacing.s)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("compose.ai-bar")
        }
    }

    private var hasPrompt: Bool { !prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }

    private var promptPill: some View {
        InputBar {
            if let close {
                InputBarAction(kind: .dismiss(systemImage: "xmark"), label: "Hide AI",
                               identifier: "compose.ai-bar.close", action: close)
            }
        } content: {
            InputBarField(prompt: "Ask AI to write or change…", text: $prompt, focus: $isPromptFocused,
                          leadingInset: close == nil ? InputBarMetrics.textInset - InputBarMetrics.actionInset : 0,
                          onSubmit: submit)
                .disabled(!model.canStart)
                .accessibilityIdentifier("compose.ai-bar.prompt")
        } trailing: {
            if model.isRunning {
                InputBarAction(kind: .busy, label: "Writing")
            } else {
                InputBarAction(kind: .submit(systemImage: "checkmark"), label: "Ask AI",
                               identifier: "compose.ai-bar.submit", isEnabled: hasPrompt && model.canStart, action: submit)
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.m)
    }

    /// The chips scroll; More stays in reach beside them. The popover of the Mac and iPad is AI's
    /// one way in there; the iPhone's bar stays as it was.
    private var chips: some View {
        HStack(spacing: 0) {
            chipRow
            if close == nil {
                ComposeAIBarMoreMenu(model: model, adjust: { isPromptFocused = true }, writingTools: writingTools)
                    .padding(.leading, PlainpostTokens.Spacing.s)
                    .padding(.trailing, PlainpostTokens.Spacing.m)
            }
        }
    }

    private var chipRow: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                chip("Finish it", id: "finish", enabled: canFinish) {
                    Task { await model.finishIt() }
                }
                chip("Shorter", id: "shorter", enabled: model.canRewrite) {
                    model.perform(.shorten, output: .ghost)
                }
                chip("More formal", id: "formal", enabled: model.canRewrite) {
                    model.perform(.makeFormal, output: .ghost)
                }
                chip("Fix grammar", id: "grammar", enabled: model.canRewrite) {
                    model.perform(.proofread, output: .ghost)
                }
                if let language = translateLanguage {
                    chip("Translate to \(language.localizedName)", id: "translate", enabled: model.canRewrite) {
                        model.perform(.translate(languageCode: language.id), output: .ghost)
                    }
                }
            }
            .padding(.horizontal, PlainpostTokens.Spacing.m)
            .padding(.vertical, 1)
        }
    }

    /// Finish it drafts a reply from nothing, or expands what's written.
    private var canFinish: Bool {
        model.canStart && (model.composer.hasAuthoredBodyText || model.showsDraftReply)
    }

    private var translateLanguage: TranslationLanguageOption? {
        let composer = model.composer
        let recipients = TemplateRecipientList.split(composer.to) + TemplateRecipientList.split(composer.cc)
        return ComposeAITranslateSuggestion.suggestion(
            recipients: recipients,
            userLanguages: ComposeAITranslateSuggestion.userLanguages(options: model.translationLanguages),
            options: model.translationLanguages
        )
    }

    private func chip(_ title: String, id: String, enabled: Bool, action: @escaping () -> Void) -> some View {
        Button(title, action: action)
            .buttonStyle(.plainpost(.secondary, size: .regular, shape: .capsule))
            .disabled(!enabled)
            .accessibilityIdentifier("compose.ai-bar.chip.\(id)")
    }

    private func submit() {
        let text = prompt.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty, model.canStart else { return }
        prompt = ""
        isPromptFocused = false
        model.perform(.adjust(instruction: text), output: .ghost)
    }
}

/// Apple's Writing Tools as the AI bar's More offers them.
struct ComposeAIBarWritingTools {
    let open: () -> Void
    let isDisabled: Bool
}

/// The AI bar's More: every other thing AI can do to the text, each offered as ghost text like
/// the chips. Adjust prompt… goes to the bar's own prompt.
struct ComposeAIBarMoreMenu: View {
    @ObservedObject var model: ComposeAIMenuModel
    let adjust: () -> Void
    var writingTools: ComposeAIBarWritingTools? = nil

    enum Entry: CaseIterable {
        case draftReply, adjust, proofread, paragraphs, translate, expand, shorten, friendlier, neutral, formal, clearer

        var title: String {
            switch self {
            case .draftReply: "Draft reply"
            case .adjust: "Adjust prompt…"
            case .proofread: "Proofread"
            case .paragraphs: "Break into paragraphs"
            case .translate: "Translate to"
            case .expand: "Expand text"
            case .shorten: "Shorten text"
            case .friendlier: "Make more friendly"
            case .neutral: "Make more neutral"
            case .formal: "Make more formal"
            case .clearer: "Make clearer"
            }
        }

        var symbol: String {
            switch self {
            case .draftReply: "arrowshape.turn.up.left"
            case .adjust: "slider.horizontal.3"
            case .proofread: "checkmark.circle"
            case .paragraphs: "text.alignleft"
            case .translate: "translate"
            case .expand: "arrow.up.left.and.arrow.down.right"
            case .shorten: "arrow.down.right.and.arrow.up.left"
            case .friendlier: "face.smiling"
            case .neutral: "equal.circle"
            case .formal: "briefcase"
            case .clearer: "text.magnifyingglass"
            }
        }

        var identifier: String {
            switch self {
            case .draftReply: "compose.ai-menu.draft-reply"
            case .adjust: "compose.ai-menu.adjust"
            case .proofread: "compose.ai-menu.proofread"
            case .paragraphs: "compose.ai-menu.paragraphs"
            case .translate: "compose.ai-menu.translate"
            case .expand: "compose.ai-menu.expand"
            case .shorten: "compose.ai-menu.shorten"
            case .friendlier: "compose.ai-menu.friendlier"
            case .neutral: "compose.ai-menu.neutral"
            case .formal: "compose.ai-menu.formal"
            case .clearer: "compose.ai-menu.clearer"
            }
        }

        /// The rewrite it runs; the rest (Draft reply, Adjust, Translate) aren't plain rewrites.
        var rewrite: ComposeAIAction? {
            switch self {
            case .proofread: .proofread
            case .paragraphs: .breakIntoParagraphs
            case .expand: .expand
            case .shorten: .shorten
            case .friendlier: .makeFriendlier
            case .neutral: .makeNeutral
            case .formal: .makeFormal
            case .clearer: .makeClearer
            case .draftReply, .adjust, .translate: nil
            }
        }
    }

    var body: some View {
        Menu {
            if model.showsDraftReply {
                button(.draftReply, enabled: model.canStart) {
                    Task { await model.runDraftReply(output: .ghost) }
                }
            }
            button(.adjust, enabled: model.canStart, action: adjust)
            rewrites([.proofread, .paragraphs])
            Divider()
            Menu(Entry.translate.title, systemImage: Entry.translate.symbol) {
                ForEach(model.translationLanguages) { option in
                    Button(option.localizedName) { model.perform(.translate(languageCode: option.id), output: .ghost) }
                        .accessibilityIdentifier("compose.ai-menu.translate.\(option.id)")
                }
            }
            .disabled(!model.canRewrite || model.translationLanguages.isEmpty)
            .accessibilityIdentifier(Entry.translate.identifier)
            Divider()
            rewrites([.expand, .shorten])
            Divider()
            rewrites([.friendlier, .neutral, .formal, .clearer])
            if let writingTools {
                Divider()
                Button(ComposeAIFooterAction.writingToolsTitle, systemImage: ComposeAIFooterAction.writingToolsSymbol,
                       action: writingTools.open)
                    .disabled(writingTools.isDisabled)
                    .accessibilityIdentifier("compose.ai-bar.writing-tools")
            }
            if let footer = model.footer {
                Divider()
                Text(footer)
            }
        } label: {
            HStack(spacing: PlainpostTokens.Spacing.xs) {
                Text("More")
                Image(systemName: "chevron.down").font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
            }
        }
        // The chips' face: the kit's secondary capsule.
        .menuStyle(.button)
        .buttonStyle(.plainpost(.secondary, size: .regular, shape: .capsule))
        .menuIndicator(.hidden)
        .fixedSize()
        .disabled(model.composer.isWorking)
        .accessibilityIdentifier("compose.ai-bar.more")
    }

    private func button(_ entry: Entry, enabled: Bool, action: @escaping () -> Void) -> some View {
        Button(entry.title, systemImage: entry.symbol, action: action)
            .disabled(!enabled)
            .accessibilityIdentifier(entry.identifier)
    }

    private func rewrites(_ entries: [Entry]) -> some View {
        ForEach(entries, id: \.self) { entry in
            if let action = entry.rewrite {
                button(entry, enabled: model.canRewrite) { model.perform(action, output: .ghost) }
            }
        }
    }
}

/// Undo and Keep for the AI text shown in grey in the body, as the AI bar's pill: ✕ takes it
/// back, ✓ in the accent keeps it.
struct ComposeAIGhostControls: View {
    @ObservedObject var model: ComposeAIMenuModel

    var body: some View {
        InputBar {
            InputBarAction(kind: .dismiss(systemImage: "xmark"), label: "Undo",
                           identifier: "compose.ai-ghost.undo", action: model.discardGhost)
        } content: {
            Text("Keep this suggestion?")
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                // Two lines at large text rather than "Keep this sugg…"; ✕ and ✓ stay beside it.
                .lineLimit(2)
                .fixedSize(horizontal: false, vertical: true)
        } trailing: {
            InputBarAction(kind: .submit(systemImage: "checkmark"), label: "Keep",
                           identifier: "compose.ai-ghost.keep", action: model.keepGhost)
        }
        .padding(.horizontal, PlainpostTokens.Spacing.m)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("compose.ai-ghost")
    }
}

extension View {
    /// Compose's ✦ breathes while AI writes, in the iPhone's footer and the Mac's.
    func composeAIBreathes(_ isRunning: Bool) -> some View {
        symbolEffect(.breathe.pulse.byLayer, isActive: isRunning)
    }
}

/// ✦ on the Mac and iPad: opens the AI bar in a popover (⌘J). Closing it with AI text still
/// waiting drops that text; the body stays as it was.
public struct ComposeAIBarButton: View {
    @ObservedObject private var model: ComposeAIMenuModel
    @State private var ownIsPresented = false
    private let hostIsPresented: Binding<Bool>?
    private let bindsShortcut: Bool

    public init(model: ComposeAIMenuModel) {
        self.init(model: model, isPresented: nil, bindsShortcut: true)
    }

    /// `isPresented`: the host's, so its ⌘K palette can open the bar too. `bindsShortcut`
    /// false leaves ⌘J to the host (the inline composer binds it only while it has focus).
    init(model: ComposeAIMenuModel, isPresented: Binding<Bool>?, bindsShortcut: Bool) {
        _model = ObservedObject(wrappedValue: model)
        hostIsPresented = isPresented
        self.bindsShortcut = bindsShortcut
    }

    private var isPresented: Binding<Bool> { hostIsPresented ?? $ownIsPresented }

    public var body: some View {
        if model.isVisible {
            let button = Button {
                isPresented.wrappedValue.toggle()
            } label: {
                Label("AI", systemImage: "sparkles")
                    .composeAIBreathes(model.isRunning)
            }
            .help("AI (⌘J)")
            .accessibilityIdentifier("compose.ai-bar.open")
            Group {
                if bindsShortcut {
                    button.keyboardShortcut("j", modifiers: [.command])
                } else {
                    button
                }
            }
            .popover(isPresented: isPresented, arrowEdge: .bottom) {
                ComposeAIBar(model: model)
                    .frame(width: 400)
                    .padding(.vertical, PlainpostTokens.Spacing.xs)
            }
            .onChange(of: isPresented.wrappedValue) { _, presented in
                if !presented { model.discardGhost() }
            }
        }
    }
}
