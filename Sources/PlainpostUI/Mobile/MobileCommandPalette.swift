#if os(iOS)
import SwiftUI

/// One row of Command: an action the screen already has elsewhere (a bar, a menu, the drawer).
struct MobileCommand: Identifiable {
    let id: String
    let title: String
    let systemImage: String
    var isEnabled = true
    var isDestructive = false
    /// Other words Command finds it by.
    var keywords: [String] = []
    /// The suffix of the item's accessibility identifier where a menu shows it too; `id` otherwise.
    var accessibilityID: String?
    let run: @MainActor () -> Void
}

extension MobileCommand {
    /// A catalogue command (`MailCommandCatalog`) as Command lists it: its contract ID, words and glyph. `legacyID`
    /// keeps the accessibility identifier the screen's other menus give it (`command.row.star`).
    init(
        _ command: MailCommandID, legacyID: String, isEnabled: Bool = true, keywords: [String] = [],
        run: @escaping @MainActor () -> Void
    ) {
        let entry = MailCommandCatalog[command]
        self.init(
            id: command.rawValue, title: entry.title, systemImage: entry.systemImage, isEnabled: isEnabled,
            isDestructive: entry.isDestructive, keywords: keywords, accessibilityID: legacyID, run: run
        )
    }
}

/// What the shell adds to a list's Command, around the list's own commands.
struct MobileShellCommands {
    /// Search, Ask AI, the drawer's places and Calendar.
    var leading: [MobileCommand] = []
    /// The accounts, Agent Approvals and Settings.
    var trailing: [MobileCommand] = []
}

/// The commands a screen offers, presented over it after a pull: the screen's own header (the
/// conversation, on a conversation), the list, and "Tap to type…" with ✕ at the bottom. A
/// chosen command runs once Command has closed, so the sheets it opens have the screen to
/// present from.
struct MobileCommandPaletteModifier<Header: View>: ViewModifier {
    @Binding var isPresented: Bool
    let commands: () -> [MobileCommand]
    @ViewBuilder let header: () -> Header
    @State private var pending: MobileCommand?

    func body(content: Content) -> some View {
        content
            .fullScreenCover(isPresented: $isPresented, onDismiss: runPending) {
                MobileCommandPalette(
                    commands: commands(),
                    header: header(),
                    choose: { command in
                        pending = command
                        dismiss()
                    },
                    close: dismiss
                )
                .presentationBackground(.clear)
            }
    }

    /// Command fades itself out; the cover then goes without the system's slide.
    private func dismiss() {
        withTransaction(\.disablesAnimations, true) { isPresented = false }
    }

    private func runPending() {
        guard let command = pending else { return }
        pending = nil
        command.run()
    }
}

enum MobileCommandPresentation {
    /// Up without the system's slide: Command fades and rises in itself.
    @MainActor static func present(_ isPresented: Binding<Bool>) {
        withTransaction(\.disablesAnimations, true) { isPresented.wrappedValue = true }
    }
}

extension View {
    /// Command over this screen while `isPresented`. Present it with `MobileCommandPresentation.present`.
    func mobileCommandPalette<Header: View>(
        isPresented: Binding<Bool>, commands: @escaping () -> [MobileCommand], @ViewBuilder header: @escaping () -> Header
    ) -> some View {
        modifier(MobileCommandPaletteModifier(isPresented: isPresented, commands: commands, header: header))
    }

    func mobileCommandPalette(isPresented: Binding<Bool>, commands: @escaping () -> [MobileCommand]) -> some View {
        mobileCommandPalette(isPresented: isPresented, commands: commands) { EmptyView() }
    }
}

struct MobileCommandPalette<Header: View>: View {
    let commands: [MobileCommand]
    let header: Header
    let choose: (MobileCommand) -> Void
    let close: () -> Void
    @State private var query = ""
    @State private var isShown = false
    @FocusState private var isTyping: Bool

    private var shown: [MobileCommand] {
        MobileCommandRanking.ranked(commands, query: query, title: \.title, keywords: \.keywords)
    }

    var body: some View {
        let shown = shown
        ZStack(alignment: .top) {
            Rectangle()
                .fill(.black.opacity(isShown ? 0.35 : 0))
                .background(isShown ? AnyShapeStyle(.ultraThinMaterial) : AnyShapeStyle(.clear))
                .ignoresSafeArea()
                .onTapGesture { leave(running: nil) }
                .accessibilityHidden(true)
            VStack(spacing: 14) {
                header
                    .padding(.horizontal, PlainpostTokens.Spacing.s)
                list(shown)
            }
            .offset(y: isShown ? 0 : 80)
            .opacity(isShown ? 1 : 0)
        }
        .safeAreaInset(edge: .bottom, spacing: 0) { bottomBar(shown) }
        .onAppear {
            withAnimation(.snappy(duration: 0.3)) { isShown = true }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("command.palette")
        .accessibilityAction(.escape) { leave(running: nil) }
    }

    private func list(_ shown: [MobileCommand]) -> some View {
        ScrollView {
            LazyVStack(spacing: 0) {
                ForEach(Array(shown.enumerated()), id: \.element.id) { index, command in
                    row(command)
                    if index < shown.count - 1 {
                        // Under the titles, past the glyph's circle.
                        Divider().padding(.leading, Self.dividerInset)
                    }
                }
                if shown.isEmpty {
                    Text("No matching commands")
                        .font(.body)
                        .foregroundStyle(.secondary)
                        .frame(maxWidth: .infinity, minHeight: 120)
                        .accessibilityIdentifier("command.empty")
                }
            }
            .padding(.horizontal, PlainpostTokens.Spacing.xl)
            .padding(.top, PlainpostTokens.Spacing.s)
        }
        .scrollDismissesKeyboard(.interactively)
        .contentMargins(.bottom, PlainpostTokens.Spacing.xxl, for: .scrollContent)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background {
            UnevenRoundedRectangle(
                topLeadingRadius: PlainpostTokens.Radius.sheet, topTrailingRadius: PlainpostTokens.Radius.sheet, style: .continuous
            )
                .fill(PlainpostTokens.Palette.cardFill)
                .ignoresSafeArea(edges: .bottom)
        }
    }

    /// The rows' dividers start under the titles: the list's side padding, the glyph's circle
    /// and the gap after it.
    private static var dividerInset: CGFloat {
        let look = PlainpostRowLook.look(.command)
        return PlainpostTokens.Spacing.xl + look.iconColumnWidth + look.spacing
    }

    private func row(_ command: MobileCommand) -> some View {
        Button { leave(running: command) } label: {
            PlainpostRow(systemImage: command.systemImage, title: command.title, style: .command)
        }
        .buttonStyle(.plain)
        .disabled(!command.isEnabled)
        .opacity(command.isEnabled ? 1 : 0.4)
        .accessibilityIdentifier("command.row.\(command.accessibilityID ?? command.id)")
    }

    private func bottomBar(_ shown: [MobileCommand]) -> some View {
        GlassEffectContainer(spacing: PlainpostTokens.Spacing.m) {
            HStack(spacing: PlainpostTokens.Spacing.m) {
                SearchField(style: .glass) {
                    TextField("Tap to type…", text: $query)
                        .focused($isTyping)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .submitLabel(.go)
                        .onSubmit {
                            if let first = shown.first(where: \.isEnabled) { leave(running: first) }
                        }
                        .accessibilityIdentifier("command.field")
                }
                Button { leave(running: nil) } label: {
                    Image(systemName: "xmark")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl, weight: .medium))
                        .foregroundStyle(.primary)
                        .frame(width: 54, height: 54)
                        .contentShape(Circle())
                }
                .buttonStyle(.plain)
                .glassEffect(.regular.interactive(), in: Circle())
                .accessibilityLabel("Close")
                .accessibilityIdentifier("command.close")
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.bottom, PlainpostTokens.Spacing.s)
        .opacity(isShown ? 1 : 0)
    }

    /// Fades out, then closes, running `command` once the screen is back.
    private func leave(running command: MobileCommand?) {
        isTyping = false
        withAnimation(.easeIn(duration: 0.16)) { isShown = false } completion: {
            if let command { choose(command) } else { close() }
        }
    }
}

/// The conversation at the top of its Command: who, when, the subject and the summary line.
struct MobileCommandConversationCard: View {
    let sender: String
    let date: String
    let subject: String
    let summary: String?

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            HStack(alignment: .firstTextBaseline) {
                Text(sender)
                    .font(PlainpostTokens.Typography.sheetTitle.weight(.medium))
                    .lineLimit(1)
                Spacer(minLength: PlainpostTokens.Spacing.s)
                Text(date)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
            }
            Text(subject)
                .font(.body)
                .lineLimit(2)
            if let summary, !summary.isEmpty {
                Text(summary)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .lineLimit(3)
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xl)
        .padding(.vertical, PlainpostTokens.Spacing.l)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: PlainpostTokens.Radius.sheet, style: .continuous)
                .fill(PlainpostTokens.Palette.cardFill)
        )
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("command.conversation")
    }
}
#endif
