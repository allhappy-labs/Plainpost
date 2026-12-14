import Combine
import SwiftUI

/// A toast's button: its words ("Undo", "Copy", "Open", "Retry"), identifier and tooltip.
struct PlainpostToastAction {
    let title: String
    var identifier: String?
    var help: String?
    let action: () -> Void

    init(_ title: String, identifier: String? = nil, help: String? = nil, action: @escaping () -> Void) {
        self.title = title
        self.identifier = identifier
        self.help = help
        self.action = action
    }
}

/// One toast, on both apps: what it says, its one action (Undo for everything that can be taken
/// back), and how long it stays. A window shows one at a time (`PlainpostToastPresenter`).
struct PlainpostToastItem: Identifiable {
    /// How long it shows. `.standard` is every toast's: `ToastTiming`'s, longer while VoiceOver runs
    /// and it has an action. `.sticky` stays until acted on, dismissed or withdrawn by its source
    /// (dictated words, a send still on its way).
    enum Lifetime: Equatable {
        case standard
        case fixed(Duration)
        case sticky
    }

    /// What the toast says at a moment, and whether its action is still offered then: Undo Send's
    /// "Sending in 7s", which becomes "Sending…" without Undo once its window ends.
    struct Countdown {
        let start: Date
        let text: (Date) -> (message: String, offersAction: Bool)
    }

    /// Unique per toast: a newer toast from the same source has a new one.
    let id: String
    var message: String
    var countdown: Countdown?
    var action: PlainpostToastAction?
    /// A ✕, only for a sticky toast with nothing to undo (dictated words: Discard). Undoable toasts never have one.
    var dismissal: PlainpostToastAction?
    var identifier: String?
    var messageIdentifier: String?
    /// What VoiceOver reads as it appears; the message when nil.
    var announcement: String?
    /// Lines the message keeps at ordinary text sizes: one (an address truncates in the middle) unless
    /// it is a sentence that must be read whole. At accessibility sizes it wraps.
    var lineLimit = 1
    var lifetime: Lifetime = .standard
    /// The toast went without its action: it ran out (`.expired`), was dismissed, or a newer one took
    /// its place (`.replaced`). The source drops what it showed; the change stays made.
    var onEnd: @MainActor (PlainpostToastPresenter.Ending) -> Void = { _ in }

    init(
        id: String, message: String, countdown: Countdown? = nil, action: PlainpostToastAction? = nil,
        dismissal: PlainpostToastAction? = nil, identifier: String? = nil, messageIdentifier: String? = nil,
        announcement: String? = nil, lineLimit: Int = 1, lifetime: Lifetime = .standard,
        onEnd: @escaping @MainActor (PlainpostToastPresenter.Ending) -> Void = { _ in }
    ) {
        self.id = id
        self.message = message
        self.countdown = countdown
        self.action = action
        self.dismissal = dismissal
        self.identifier = identifier
        self.messageIdentifier = messageIdentifier
        self.announcement = announcement
        self.lineLimit = lineLimit
        self.lifetime = lifetime
        self.onEnd = onEnd
    }
}

/// The window's one toast slot, on both apps (each window's `MailSession` owns one). A newer toast
/// takes the place of the one showing: that one's change stays made, and a sticky one comes back
/// once the slot is free again. A toast goes when its time is up (paused while the pointer is over
/// it or a finger holds it), when it is dismissed, when its action runs (once), or when its source
/// withdraws it. ⌘Z doesn't come here: the undo ledger is the logic, the toast only its face.
@MainActor
final class PlainpostToastPresenter: ObservableObject {
    enum Ending: Equatable { case expired, dismissed, replaced }

    @Published private(set) var current: PlainpostToastItem?
    /// Sticky toasts a newer one covered, oldest first; the newest comes back when the slot frees.
    private(set) var parked: [PlainpostToastItem] = []
    private(set) var isPaused = false

    var isVoiceOverRunning: @MainActor () -> Bool = { MailAnnouncement.isVoiceOverRunning }
    var now: () -> Date = Date.init
    var sleep: @Sendable (Duration) async -> Void = { try? await Task.sleep(for: $0) }

    private var remaining: Duration?
    private var startedAt: Date?
    private var expiry: Task<Void, Never>?

    init() {}

    /// Shows `item`. The same ID updates the toast in place and keeps its time; a new one replaces
    /// what shows.
    func show(_ item: PlainpostToastItem) {
        if let current, current.id == item.id {
            self.current = item
            return
        }
        parked.removeAll { $0.id == item.id }
        let previous = current
        current = item
        startTimer(for: item)
        guard let previous else { return }
        if previous.lifetime == .sticky {
            parked.append(previous)
        } else {
            previous.onEnd(.replaced)
        }
    }

    /// New words for a toast still showing or covered (`item.id`'s); nothing for one that has gone.
    func update(_ item: PlainpostToastItem) {
        if current?.id == item.id {
            current = item
        } else if let index = parked.firstIndex(where: { $0.id == item.id }) {
            parked[index] = item
        }
    }

    /// The source took `id` back (its window ended, ⌘Z undid it, it changed): it goes without `onEnd`.
    func retract(_ id: String) {
        parked.removeAll { $0.id == id }
        guard current?.id == id else { return }
        clear()
        unpark()
    }

    /// The toast's button: runs once, and the toast goes.
    func performAction() {
        guard let item = current, let action = item.action, offersAction(item, at: now()) else { return }
        clear()
        action.action()
        unpark()
    }

    /// The ✕ (a sticky toast's dismissal button).
    func performDismissal() {
        guard let item = current, let dismissal = item.dismissal else { return }
        clear()
        dismissal.action()
        unpark()
    }

    /// Swiped away, or VoiceOver's Dismiss.
    func dismiss() {
        guard let item = current else { return }
        clear()
        item.onEnd(.dismissed)
        unpark()
    }

    /// The pointer is over the toast, or a finger holds it: its time stops until let go.
    func setPaused(_ paused: Bool) {
        guard paused != isPaused else { return }
        isPaused = paused
        if paused {
            if let startedAt, let remaining {
                self.remaining = max(.zero, remaining - .seconds(now().timeIntervalSince(startedAt)))
            }
            startedAt = nil
            expiry?.cancel()
            expiry = nil
        } else {
            runTimer()
        }
    }

    /// How long `item` shows: the standard time (longer with VoiceOver and an action), its own, or until it goes.
    func duration(of item: PlainpostToastItem) -> Duration? {
        switch item.lifetime {
        case .standard: ToastTiming.dismissDelay(hasUndo: item.action != nil, voiceOverRunning: isVoiceOverRunning())
        case .fixed(let duration): duration
        case .sticky: nil
        }
    }

    func offersAction(_ item: PlainpostToastItem, at date: Date) -> Bool {
        guard item.action != nil else { return false }
        return item.countdown?.text(date).offersAction ?? true
    }

    private func startTimer(for item: PlainpostToastItem) {
        expiry?.cancel()
        expiry = nil
        startedAt = nil
        remaining = duration(of: item)
        if !isPaused { runTimer() }
    }

    private func runTimer() {
        guard let remaining, let id = current?.id else { return }
        startedAt = now()
        let sleep = sleep
        expiry = Task { [weak self] in
            await sleep(remaining)
            guard !Task.isCancelled, let self, self.current?.id == id, !self.isPaused else { return }
            let item = self.current
            self.clear()
            item?.onEnd(.expired)
            self.unpark()
        }
    }

    private func clear() {
        expiry?.cancel()
        expiry = nil
        remaining = nil
        startedAt = nil
        isPaused = false
        current = nil
    }

    private func unpark() {
        guard current == nil, let item = parked.popLast() else { return }
        current = item
        startTimer(for: item)
    }
}

/// One toast's metrics: a 44 pt target on the iPhone, where the toast takes the width it's given and
/// Undo sits at the trailing edge; a compact capsule on the Mac that hugs its words. Pure, so one test
/// covers both apps.
public struct PlainpostToastLook: Equatable {
    /// The height every button's target reaches.
    public let targetHeight: CGFloat
    public let horizontalPadding: CGFloat
    public let verticalPadding: CGFloat
    /// Between the words and the action.
    public let spacing: CGFloat
    public let titleFont: Font
    /// Whether the toast fills the width it's given (its action at the trailing edge).
    public let fillsWidth: Bool

    public static var current: PlainpostToastLook {
        #if os(macOS)
        .init(
            targetHeight: 32, horizontalPadding: PlainpostTokens.Spacing.l,
            verticalPadding: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs, spacing: PlainpostTokens.Spacing.m,
            titleFont: PlainpostTokens.Typography.headline, fillsWidth: false)
        #else
        .init(
            targetHeight: PlainpostTokens.Metrics.hitTarget, horizontalPadding: PlainpostTokens.Spacing.l,
            verticalPadding: 0, spacing: PlainpostTokens.Spacing.m,
            titleFont: PlainpostTokens.Typography.callout.weight(.semibold), fillsWidth: true)
        #endif
    }

    /// The message's line limit: its own at ordinary sizes, none at accessibility sizes.
    public static func lineLimit(_ limit: Int, accessibilitySize: Bool) -> Int? {
        accessibilitySize ? nil : limit
    }

    /// The message as shown: on the iPhone, whose text hyphenates, an address in it wraps at its parts
    /// (`IdentifierLineBreaks`), never mid-word. VoiceOver reads the message as written.
    public static func shown(_ message: String) -> String {
        #if os(iOS)
        message.split(separator: " ", omittingEmptySubsequences: false)
            .map { $0.contains("@") ? IdentifierLineBreaks.breakable(String($0)) : String($0) }
            .joined(separator: " ")
        #else
        message
        #endif
    }
}

/// The one toast for both apps: a glass capsule with one line of semibold words and, at its trailing
/// edge, its action in the accent colour. No glyph, and no ✕ unless a sticky toast has nothing to undo.
struct PlainpostToast: View {
    let item: PlainpostToastItem
    var perform: () -> Void
    var dismissal: () -> Void
    var dismiss: (() -> Void)?
    var setPaused: (Bool) -> Void = { _ in }

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @State private var drag: CGFloat = 0

    /// A toast shown by the window's slot.
    init(item: PlainpostToastItem, presenter: PlainpostToastPresenter) {
        self.item = item
        self.perform = { presenter.performAction() }
        self.dismissal = { presenter.performDismissal() }
        self.dismiss = { presenter.dismiss() }
        self.setPaused = { presenter.setPaused($0) }
    }

    /// A toast on its own (the design kit, snapshots): its buttons run their actions.
    init(_ message: String, action: PlainpostToastAction? = nil, identifier: String? = nil) {
        let item = PlainpostToastItem(id: message, message: message, action: action, identifier: identifier)
        self.item = item
        self.perform = { action?.action() }
        self.dismissal = {}
        self.dismiss = nil
    }

    private var look: PlainpostToastLook { .current }

    var body: some View {
        Group {
            if let countdown = item.countdown {
                TimelineView(.periodic(from: countdown.start, by: 1)) { context in
                    let now = countdown.text(context.date)
                    content(message: now.message, offersAction: now.offersAction)
                }
            } else {
                content(message: item.message, offersAction: true)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(item.identifier ?? "")
        .modifier(ToastDismissAction(dismiss: dismiss))
        .offset(y: drag)
        #if os(iOS)
        // A finger on the toast holds it; a swipe down sends it away.
        .simultaneousGesture(
            DragGesture(minimumDistance: 0)
                .onChanged { value in
                    setPaused(true)
                    drag = max(0, value.translation.height)
                }
                .onEnded { value in
                    if dismiss != nil, value.translation.height > 24 || value.predictedEndTranslation.height > 60 {
                        dismiss?()
                    } else {
                        withAnimation(.snappy) { drag = 0 }
                        setPaused(false)
                    }
                }
        )
        #else
        .onHover { setPaused($0) }
        #endif
        .task(id: item.id) {
            MailAnnouncement.post(item.announcement ?? item.message)
        }
    }

    private func content(message: String, offersAction: Bool) -> some View {
        HStack(spacing: look.spacing) {
            Text(verbatim: PlainpostToastLook.shown(message))
                .accessibilityLabel(message)
                .lineLimit(PlainpostToastLook.lineLimit(item.lineLimit, accessibilitySize: dynamicTypeSize.isAccessibilitySize))
                .truncationMode(.middle)
                .fixedSize(horizontal: false, vertical: true)
                .frame(minHeight: look.targetHeight)
                .accessibilityIdentifier(item.messageIdentifier ?? "")
            // On the iPhone every toast spans the same width, with or without an action.
            if look.fillsWidth {
                Spacer(minLength: PlainpostTokens.Spacing.s)
            }
            if let action = item.action, offersAction {
                Button(action: perform) {
                    // The target is inside the label: a frame outside a button doesn't widen what it takes.
                    Text(action.title)
                        .lineLimit(1)
                        .fixedSize()
                        .frame(minWidth: PlainpostTokens.Metrics.hitTarget, minHeight: look.targetHeight)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .help(action.help ?? "")
                .accessibilityIdentifier(action.identifier ?? "")
            }
            if let close = item.dismissal {
                Button(action: dismissal) {
                    Image(systemName: "xmark")
                        .font(PlainpostTokens.Typography.caption.weight(.semibold))
                        .frame(width: look.targetHeight, height: look.targetHeight)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .help(close.help ?? close.title)
                .accessibilityLabel(close.title)
                .accessibilityIdentifier(close.identifier ?? "")
            }
        }
        .font(look.titleFont)
        .padding(.horizontal, look.horizontalPadding)
        .padding(.vertical, look.verticalPadding)
        .glassEffect(.regular, in: Capsule())
    }
}

/// Where the window's toast shows: the iPhone's above its bars, the Mac's at the bottom centre of the
/// mail window. One at a time; each new one is read by VoiceOver as it appears.
struct PlainpostToastSlot: View {
    @ObservedObject var presenter: PlainpostToastPresenter
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        ZStack {
            if let item = presenter.current {
                PlainpostToast(item: item, presenter: presenter)
                    .id(item.id)
                    .transition(reduceMotion ? .opacity : .move(edge: .bottom).combined(with: .opacity))
            }
        }
        .animation(reduceMotion ? nil : .default, value: presenter.current?.id)
    }
}

private struct ToastDismissAction: ViewModifier {
    let dismiss: (() -> Void)?

    func body(content: Content) -> some View {
        if let dismiss {
            content.accessibilityAction(named: "Dismiss", dismiss)
        } else {
            content
        }
    }
}
