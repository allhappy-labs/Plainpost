#if DEBUG
import SwiftUI

/// Every primitive of the kit in every role, size and state, for screenshots and review: the
/// seeded Mac app opens it with `PLAINPOST_SEEDED_DESIGN_KIT=1`, the iPhone app with
/// `PLAINPOST_DESIGN_KIT_PREVIEW=1` (`testCaptureDesignKit`). Hover and pressed states, which a
/// screenshot can't reach, are drawn from the look models (`PlainpostButtonLook`,
/// `PlainpostIconButtonLook`, `HoverTileLook`) as static swatches.
public struct DesignKitGallery: View {
    /// The gallery's pages: the primitives, or the form kit (`DesignKitGalleryForms`).
    public enum Page: String, CaseIterable, Identifiable, Sendable {
        case kit, forms
        public var id: String { rawValue }
        var title: String { self == .kit ? "Kit" : "Forms" }

        /// The page `PLAINPOST_DESIGN_KIT_PAGE` asks for (`forms`), else the primitives.
        public static var requested: Page {
            Page(rawValue: ProcessInfo.processInfo.environment["PLAINPOST_DESIGN_KIT_PAGE"] ?? "") ?? .kit
        }
    }

    @State private var page: Page

    public init(page: Page = .requested) {
        _page = State(initialValue: page)
    }

    public var body: some View {
        VStack(spacing: 0) {
            Picker("Page", selection: $page) {
                ForEach(Page.allCases) { Text($0.title).tag($0) }
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .fixedSize()
            .padding(PlainpostTokens.Spacing.m)
            .accessibilityIdentifier("designKit.page")
            switch page {
            case .kit: primitives
            case .forms: NavigationStack { DesignKitGalleryForms() }
            }
        }
        .background(PlainpostTokens.Palette.canvas)
    }

    private var primitives: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                Text("Design kit")
                    .font(PlainpostTokens.Typography.pageTitle)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("designKit.title")
                #if os(macOS)
                // Two columns, so the whole kit fits one window for a screenshot.
                HStack(alignment: .top, spacing: PlainpostTokens.Spacing.xxl) {
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) { controls }
                        .frame(width: 660, alignment: .leading)
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) { containers }
                        .frame(width: 620, alignment: .leading)
                }
                // The feedback family (U3), in two columns of its own under the primitives.
                HStack(alignment: .top, spacing: PlainpostTokens.Spacing.xxl) {
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) { feedbackLines }
                        .frame(width: 660, alignment: .leading)
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) { feedbackScreens }
                        .frame(width: 620, alignment: .leading)
                }
                DesignKitGalleryU4()
                #else
                controls
                containers
                feedbackLines
                feedbackScreens
                DesignKitGalleryU4()
                #endif
                DesignKitGalleryU5()
                DesignKitGalleryU6()
            }
            .padding(PlainpostTokens.Spacing.xl)
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .background(PlainpostTokens.Palette.canvas)
        .accessibilityIdentifier("designKit")
    }

    @ViewBuilder private var controls: some View {
        buttons
        buttonStates
        iconButtons
        tabs
        headers
    }

    @ViewBuilder private var containers: some View {
        surfaces
        selectableCards
        chips
        keycaps
        iconTiles
        hoverTiles
    }

    @ViewBuilder private var feedbackLines: some View {
        notices
        statusMessages
        loadingRows
    }

    @ViewBuilder private var feedbackScreens: some View {
        toasts
        emptyStates
    }

    // MARK: Feedback

    private var notices: some View {
        GallerySection("Notices · style × kind") {
            ForEach(PlainpostNoticeStyle.allCases, id: \.self) { style in
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                    Text(String(describing: style))
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    PlainpostNotice(.warning, title: style == .strip ? nil : "Sign in to maria@example.com again",
                                    message: "Plainpost can't reach this account until you do.", style: style,
                                    dismiss: style == .card ? nil : {}) {
                        Button("Sign In…") {}.buttonStyle(.plainpost(.secondary, size: .small))
                    }
                    PlainpostNotice(.info, message: "Remote images are hidden in this message.", systemImage: "photo",
                                    style: style, dismiss: {}) {
                        Button("Show images") {}.buttonStyle(.plainpost(.secondary, size: .small))
                    }
                    if style != .strip {
                        PlainpostNotice(.error, title: "Couldn't send", message: "The server refused the message.", style: style)
                        PlainpostNotice(.success, message: "Your mail is up to date.", style: style)
                        PlainpostNotice(.neutral, message: "Automated sender: replies may not be read.", systemImage: "gearshape", style: style)
                    }
                }
            }
        }
    }

    private var statusMessages: some View {
        GallerySection("Status messages · kind × size") {
            ForEach(StatusMessageSize.allCases, id: \.self) { size in
                GalleryRow(String(describing: size)) {
                    StatusMessage(.error, "Couldn't save", size: size)
                    StatusMessage(.warning, "Check the password", size: size)
                    StatusMessage(.success, "Password updated.", size: size)
                    StatusMessage(.info, "Waiting for the invite", systemImage: "clock", size: size)
                    StatusMessage(.neutral, "Saved", size: size)
                    StatusMessage(.error, "No glyph", showsGlyph: false, size: size)
                }
            }
        }
    }

    private var loadingRows: some View {
        GallerySection("Loading rows and AI status lines") {
            LoadingRow("Setting up your server…")
            LoadingRow("Thinking…", style: .shimmer, systemImage: "sparkles")
            LoadingRow("Drafting a reply…", style: .shimmer)
            AIStatusLine(systemImage: "translate", phase: .working("Translating 1 of 3…"), workingIdentifier: "gallery.ai") { EmptyView() }
            AIStatusLine(systemImage: "sparkles", phase: .done, workingIdentifier: "gallery.ai.done") {
                Text("Maria asks to move Thursday's review to Friday.").foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
        }
    }

    private var toasts: some View {
        GallerySection("Toasts") {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                PlainpostToast("Muted sbbclient@order.info.sbb.ch", action: PlainpostToastAction("Undo") {})
                PlainpostToast("Moved 12 to Trash", action: PlainpostToastAction("Undo") {})
                PlainpostToast("Scheduled for Mon 09:00", action: PlainpostToastAction("Undo") {})
                PlainpostToast("Couldn't schedule", action: PlainpostToastAction("Retry") {})
                PlainpostToast("Event created", action: PlainpostToastAction("Open") {})
            }
            .padding(PlainpostTokens.Spacing.l)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(PlainpostTokens.Palette.windowBackground, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card))
        }
    }

    private var emptyStates: some View {
        GallerySection("Empty states and action prompts") {
            GalleryFlow(spacing: PlainpostTokens.Spacing.m) {
                EmptyState("Inbox zero", systemImage: "tray", message: "New mail shows here.") {
                    Button("Compose") {}.buttonStyle(.plainpost(.secondary))
                }
                .frame(width: 300, height: 300)
                .plainpostSurface(.panel)
                VStack(spacing: PlainpostTokens.Spacing.m) {
                    EmptyState("No chats yet", systemImage: "sparkles", message: "Ask about your mail.", size: .compact)
                        .frame(width: 300, height: 180)
                        .plainpostSurface(.panel)
                    EmptyState.failure("Couldn't load", message: "Check your connection.", size: .compact) {
                        Button("Retry") {}.buttonStyle(.plainpost(.secondary, size: .small))
                    }
                    .frame(width: 300, height: 180)
                    .plainpostSurface(.panel)
                }
            }
            GalleryFlow(spacing: PlainpostTokens.Spacing.m) {
                ActionPrompt(
                    systemImage: "calendar", title: "Allow calendar access",
                    message: "Plainpost shows your week beside your mail.",
                    actions: [PlainpostPromptAction("Allow Access", identifier: "gallery.prompt.allow") {},
                              PlainpostPromptAction("Not Now", identifier: "gallery.prompt.notNow") {}])
                    .frame(width: 300, height: 380)
                    .plainpostSurface(.panel)
                ActionPrompt(
                    title: "Remind Me needs Plainpost Sync",
                    message: "Reminders come back when your server says so, even with the app closed.",
                    layout: .sheet,
                    actions: [PlainpostPromptAction("Get Plainpost Sync", identifier: "gallery.prompt.get") {},
                              PlainpostPromptAction("Not Now", identifier: "gallery.prompt.later") {}])
                    .padding(PlainpostTokens.Spacing.xxl)
                    .frame(width: 300)
                    .plainpostSurface(.panel)
            }
        }
    }

    // MARK: Buttons

    private var buttons: some View {
        GallerySection("Buttons · role × size") {
            ForEach(PlainpostButtonRole.allCases, id: \.self) { role in
                GalleryRow(String(describing: role)) {
                    ForEach([PlainpostButtonSize.small, .regular, .large], id: \.self) { size in
                        Button(String(describing: size).capitalized) {}
                            .buttonStyle(.plainpost(role, size: size))
                    }
                    Button("Capsule") {}
                        .buttonStyle(.plainpost(role, shape: .capsule))
                    Button("Disabled") {}
                        .buttonStyle(.plainpost(role))
                        .disabled(true)
                    if role == .quiet || role == .link {
                        Button("Inline") {}
                            .buttonStyle(.plainpost(role, size: .inline))
                    }
                }
            }
            Button("Full width primary") {}
                .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: true))
                .frame(maxWidth: 360)
        }
    }

    private var buttonStates: some View {
        GallerySection("Buttons · states (rest, hover, pressed, disabled)") {
            ForEach(PlainpostButtonRole.allCases, id: \.self) { role in
                GalleryRow(String(describing: role)) {
                    ForEach(GalleryState.allCases, id: \.self) { state in
                        ButtonLookSwatch(role: role, state: state)
                    }
                }
            }
        }
    }

    // MARK: Icon buttons

    private var iconButtons: some View {
        GallerySection("Icon buttons · background × state") {
            ForEach(PlainpostIconBackground.allCases, id: \.self) { background in
                GalleryRow(String(describing: background)) {
                    iconButton(background)
                    iconButton(background, isActive: true)
                    iconButton(background, isSelected: true)
                    iconButton(background).disabled(true)
                    if background == .accent {
                        iconButton(background, isBusy: true).disabled(true)
                    }
                    if !(background == .glass || background == .accent) {
                        ForEach([GalleryState.hover, .pressed], id: \.self) { state in
                            IconLookSwatch(background: background, state: state)
                        }
                    }
                }
            }
            Text("rest · active · selected · disabled (accent: · busy) · hover · pressed (look swatches; glass and accent press by scale)")
                .font(PlainpostTokens.Typography.caption)
                .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
        }
    }

    @ViewBuilder
    private func iconButton(
        _ background: PlainpostIconBackground, isActive: Bool = false, isSelected: Bool = false, isBusy: Bool = false
    ) -> some View {
        let symbol = background == .accent ? "paperplane.fill" : isActive ? "star.fill" : "star"
        Button {} label: {
            if background.isCircular {
                Image(systemName: symbol)
            } else {
                PlainpostIconGlyph(systemImage: symbol)
            }
        }
        .buttonStyle(.plainpostIcon(background, diameter: background == .circle ? nil : 36,
                                    isActive: isActive, isSelected: isSelected, isBusy: isBusy))
    }

    private var tabs: some View {
        GallerySection("Tabs") {
            HStack(spacing: 0) {
                ForEach(["Important", "Other", "News"], id: \.self) { title in
                    Button {} label: {
                        Text(title)
                            .font(PlainpostTokens.Typography.headerTab)
                            .padding(.horizontal, PlainpostTabMetrics.horizontalPadding)
                            .frame(height: PlainpostTokens.Metrics.iconButton)
                    }
                    .buttonStyle(.plainpostTab(isSelected: title == "Important"))
                }
            }
        }
    }

    // MARK: Surfaces and cards

    private var surfaces: some View {
        GallerySection("Surfaces") {
            GalleryFlow {
                ForEach(PlainpostSurfaceStyle.allCases, id: \.self) { style in
                    VStack(alignment: .leading, spacing: 4) {
                        Text(String(describing: style)).font(PlainpostTokens.Typography.headline)
                        Text(style.defaultRadius.isInfinite ? "capsule" : "radius \(Int(style.defaultRadius))").font(PlainpostTokens.Typography.caption)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                    .padding(PlainpostTokens.Spacing.l)
                    .frame(width: 130, height: 72, alignment: .topLeading)
                    .plainpostSurface(style)
                }
            }
        }
    }

    private var selectableCards: some View {
        GallerySection("Selectable cards") {
            GalleryFlow {
                Button {} label: { cardLabel("Rest", symbol: "server.rack") }
                    .buttonStyle(.selectableCard())
                Button {} label: { cardLabel("Selected", symbol: "qrcode.viewfinder") }
                    .buttonStyle(.selectableCard(isSelected: true))
                Button {} label: { cardLabel("Disabled", symbol: "key") }
                    .buttonStyle(.selectableCard())
                    .disabled(true)
                cardLabel("Hovered (look)", symbol: "cursorarrow")
                    .background {
                        let look = SelectableCardLook.look(isSelected: false, isHovered: true)
                        RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous).fill(look.fill)
                            .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous).fill(look.overlay ?? .clear))
                            .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous)
                                .strokeBorder(look.stroke, lineWidth: look.strokeWidth))
                    }
            }
        }
    }

    private func cardLabel(_ title: String, symbol: String) -> some View {
        VStack(spacing: 8) {
            Image(systemName: symbol)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl))
                .foregroundStyle(PlainpostTokens.Palette.accent)
            Text(title).font(PlainpostTokens.Typography.callout.weight(.medium))
        }
        .foregroundStyle(PlainpostTokens.Palette.primaryText)
        .frame(width: 130, height: 72)
    }

    // MARK: Chips, keycaps, tiles

    private var chips: some View {
        GallerySection("Chips") {
            GalleryRow("tag") {
                PlainpostChip(text: "Newsletter")
                PlainpostChip(text: "Travel", tint: MailLabelTint.tints[5])
                PlainpostChip(text: "Family", dot: MailLabelTint.tints[3])
                PlainpostChip(text: "Reminder", systemImage: "bell")
                PlainpostChip(text: "High contrast", increasedContrast: true)
            }
            GalleryRow("count") {
                PlainpostChip(text: "3", style: .count)
                PlainpostChip(text: "128", style: .count, prominent: true)
            }
            GalleryRow("removable") {
                PlainpostChip(text: "from:maria", style: .removable, onRemove: {})
                PlainpostChip(text: "has:attachment", style: .removable, tint: PlainpostTokens.Palette.accent, onRemove: {})
            }
            GalleryRow("status") {
                PlainpostChip(text: "Failed", style: .status(.error), systemImage: StatusKind.error.systemImage)
                PlainpostChip(text: "Needs review", style: .status(.warning))
                PlainpostChip(text: "Sent", style: .status(.success), systemImage: StatusKind.success.systemImage)
                PlainpostChip(text: "Waiting", style: .status(.info))
            }
        }
    }

    private var keycaps: some View {
        GallerySection("Keycaps and hint strips") {
            GalleryRow("chrome") { keys(.chrome) }
            GalleryRow("overlay") { keys(.overlay) }
            GalleryRow("card") { keys(.card) }
            GalleryRow("popover") {
                keys(.popover)
                    .padding(6)
                    .background(PlainpostTokens.CommandPopover.surface, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
            }
            HStack(spacing: 8) {
                Keycap("E"); Text("Done"); Text("·").foregroundStyle(.tertiary)
                Keycap("⌘K"); Text("Commands"); Spacer(minLength: 0); Text("Updating 1,240 of 8,300")
            }
            .hintStripChrome()
            HStack(spacing: 8) {
                Text("2 labels assigned"); Spacer(minLength: 0)
                Keycap("↩", on: .overlay); Text("Toggle"); Keycap("esc", on: .overlay); Text("Close")
            }
            .hintStripChrome(.overlay)
            .plainpostSurface(.overlay)
        }
    }

    private func keys(_ surface: KeycapSurface) -> some View {
        HStack(spacing: 6) {
            ForEach(["↩", "E", "⌘K", "Esc", "↑↓"], id: \.self) { Keycap($0, on: surface) }
        }
    }

    private var iconTiles: some View {
        GallerySection("Icon tiles · style × size") {
            GalleryRow("tinted") {
                ForEach(IconTileSize.allCases, id: \.self) { IconTile(symbol: "bell", size: $0) }
                IconTile(symbol: "iphone", tint: PlainpostTokens.Palette.statusSuccess)
            }
            GalleryRow("filled") {
                ForEach(IconTileSize.allCases, id: \.self) { IconTile(symbol: "star.fill", tint: .orange, size: $0, style: .filled) }
            }
            GalleryRow("glyph") {
                IconTile(symbol: "gearshape", size: .small, style: .glyph(isSelected: false))
                IconTile(symbol: "signature", size: .small, style: .glyph(isSelected: false))
                IconTile(symbol: "envelope", size: .small, style: .glyph(isSelected: true))
            }
        }
    }

    private var hoverTiles: some View {
        GallerySection("Hover tiles · RowSelection") {
            GalleryFlow {
                ForEach([HoverTileState.rest, .focused, .hovered, .pressed, .keyboardCursor, .selected], id: \.self) { state in
                    Text(String(describing: state))
                        .font(PlainpostTokens.Typography.body)
                        .padding(.horizontal, 10)
                        .frame(width: 140, height: 28, alignment: .leading)
                        .background { HoverTileFill(shape: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous), state: state) }
                }
                Text("selected · accent")
                    .font(PlainpostTokens.Typography.body)
                    .padding(.horizontal, 10)
                    .frame(width: 140, height: 28, alignment: .leading)
                    .background {
                        HoverTileFill(shape: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous),
                                      state: .selected, selection: .accent)
                    }
                Text("Live: point here")
                    .font(PlainpostTokens.Typography.body)
                    .padding(.horizontal, 10)
                    .frame(width: 140, height: 28, alignment: .leading)
                    .hoverTile()
            }
        }
    }

    private var headers: some View {
        GallerySection("Section and sheet headers") {
            SectionHeader("Recent attachments")
            SectionHeader("Labels") {
                Text("12").font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.tertiaryText)
            }
            SheetHeader(title: "Block sender", subtitle: "Mail from maria@example.com goes straight to Trash.", close: {})
                .padding(PlainpostTokens.Spacing.l)
                .plainpostSurface(.panel)
        }
    }
}

/// A state the gallery draws from a look model.
private enum GalleryState: CaseIterable, Hashable {
    case rest, hover, pressed, disabled
}

private struct ButtonLookSwatch: View {
    let role: PlainpostButtonRole
    let state: GalleryState

    var body: some View {
        let look = PlainpostButtonLook.look(
            role: role, isEnabled: state != .disabled, isHovered: state == .hover, isPressed: state == .pressed)
        let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous)
        Text(String(describing: state))
            .font(PlainpostButtonMetrics.font(.regular, role: role))
            .underline(look.underline)
            .foregroundStyle(look.label)
            .padding(.horizontal, PlainpostButtonMetrics.horizontalPadding(.regular, role: role))
            .frame(minHeight: PlainpostButtonMetrics.height(.regular))
            .background {
                ZStack {
                    if let fill = look.fill { shape.fill(fill) }
                    if let overlay = look.overlay { shape.fill(overlay) }
                }
            }
            .opacity(look.opacity)
    }
}

private struct IconLookSwatch: View {
    let background: PlainpostIconBackground
    let state: GalleryState

    var body: some View {
        let look = PlainpostIconButtonLook.look(
            background: background, isEnabled: true, isHovered: state == .hover, isPressed: state == .pressed)
        let circular = background.isCircular
        Image(systemName: background == .accent ? "paperplane.fill" : "star")
            .font(PlainpostTokens.Typography.glyph(circular ? 13 : PlainpostTokens.Metrics.iconGlyph))
            .foregroundStyle(look.glyph)
            .frame(width: circular ? 36 : 28, height: circular ? 36 : 28)
            .background {
                if let fill = look.fill {
                    if circular { Circle().fill(fill) } else {
                        RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous).fill(fill)
                    }
                }
            }
    }
}

private struct GallerySection<Content: View>: View {
    let title: String
    @ViewBuilder let content: () -> Content

    init(_ title: String, @ViewBuilder content: @escaping () -> Content) {
        self.title = title
        self.content = content
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SectionHeader(title.uppercased())
            content()
        }
    }
}

private struct GalleryRow<Content: View>: View {
    let title: String
    @ViewBuilder let content: () -> Content

    init(_ title: String, @ViewBuilder content: @escaping () -> Content) {
        self.title = title
        self.content = content
    }

    var body: some View {
        HStack(alignment: .center, spacing: PlainpostTokens.Spacing.s) {
            Text(title)
                .font(PlainpostTokens.Typography.caption)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(width: 76, alignment: .leading)
            GalleryFlow { content() }
        }
    }
}

/// Lays its children out left to right, wrapping to the next line.
private struct GalleryFlow: Layout {
    var spacing: CGFloat = 8

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? .infinity
        var x: CGFloat = 0, y: CGFloat = 0, lineHeight: CGFloat = 0, maxX: CGFloat = 0
        for view in subviews {
            let size = view.sizeThatFits(.unspecified)
            if x > 0, x + size.width > width { x = 0; y += lineHeight + spacing; lineHeight = 0 }
            x += size.width + spacing
            maxX = max(maxX, x - spacing)
            lineHeight = max(lineHeight, size.height)
        }
        return CGSize(width: maxX, height: y + lineHeight)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        var x = bounds.minX, y = bounds.minY, lineHeight: CGFloat = 0
        for view in subviews {
            let size = view.sizeThatFits(.unspecified)
            if x > bounds.minX, x + size.width > bounds.maxX { x = bounds.minX; y += lineHeight + spacing; lineHeight = 0 }
            view.place(at: CGPoint(x: x, y: y + (lineHeight > 0 ? 0 : 0)), proposal: ProposedViewSize(size))
            x += size.width + spacing
            lineHeight = max(lineHeight, size.height)
        }
    }
}
#endif
