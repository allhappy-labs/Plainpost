import SwiftUI

/// Where the keyboard is, which decides the hints the strip shows.
enum HintContext: Equatable { case list, conversation, compose, ask, calendar, calendarForm, calendarUnavailable, search, drawer, approvals, utilityList }

/// One keycap and what it does.
struct ShortcutHint: Equatable {
    let keys: String
    let title: String
}

enum HintStripContent {
    /// Where the app-wide show/hide choice lives.
    static let visibleStorageKey = "Plainpost.hintStrip.visible"

    /// The hints per place: the list and conversation rows list the single keys. Compose's keys and
    /// titles are the ones its own actions show (`ComposeCommand`), without AI when it's off;
    /// elsewhere ⌘K is the Command Center. ↩ in a conversation is Reply All with others on it, else Reply.
    static func hints(for context: HintContext, replyGoesToAll: Bool = true, aiAvailable: Bool = true) -> [ShortcutHint] {
        let done = ShortcutHint(keys: "E", title: "Done")
        let remind = ShortcutHint(keys: "H", title: "Remind")
        let trash = ShortcutHint(keys: "⌫", title: "Trash")
        let spam = ShortcutHint(keys: "!", title: "Spam")
        let star = ShortcutHint(keys: "S", title: "Star")
        switch context {
        case .list:
            // The everyday keys, most used first: the strip drops hints from the end when the
            // window is too narrow for all of them.
            return [done, remind, trash, spam, star, ShortcutHint(keys: "C", title: "Compose"),
                    ShortcutHint(keys: "/", title: "Search"), ShortcutHint(keys: "⌘K", title: "Command")]
        case .conversation:
            let reply = replyGoesToAll
                ? [ShortcutHint(keys: "↩", title: "Reply all"), ShortcutHint(keys: "R", title: "Reply")]
                : [ShortcutHint(keys: "↩", title: "Reply")]
            return [done, remind, trash] + reply + [ShortcutHint(keys: "⌘K", title: "Command")]
        case .compose:
            return [ShortcutHint(keys: "⌘↩", title: "Send"), ShortcutHint(keys: "⇧⌘↩", title: "Send & Done")]
                + (aiAvailable ? [ShortcutHint(keys: "⌘J", title: "AI")] : [])
                + [ShortcutHint(keys: "⇧⌘,", title: "Discard")]
        case .ask:
            return [ShortcutHint(keys: "↩", title: "Send"), ShortcutHint(keys: "⌘⌥0", title: "Hide panel"),
                    ShortcutHint(keys: "⇧⌘J", title: "New chat")]
        case .calendar:
            return [ShortcutHint(keys: "C", title: "New event"), ShortcutHint(keys: "T", title: "Today"),
             ShortcutHint(keys: "J/K", title: "Next/Previous"), ShortcutHint(keys: "D/3/W/M/A", title: "Views"),
             ShortcutHint(keys: "⌘K", title: "Command")]
        case .calendarForm:
            return [ShortcutHint(keys: "⌘↩", title: "Save event"), ShortcutHint(keys: "esc", title: "Cancel"),
             ShortcutHint(keys: "⌘K", title: "More")]
        case .calendarUnavailable:
            return [ShortcutHint(keys: "⌘K", title: "Command")]
        case .search:
            return [ShortcutHint(keys: "↩", title: "Open"), ShortcutHint(keys: "↑↓", title: "Select"),
                    ShortcutHint(keys: "Esc", title: "Back to mail"), ShortcutHint(keys: "⌘K", title: "Command")]
        case .drawer:
            return [ShortcutHint(keys: "↑↓", title: "Move"), ShortcutHint(keys: "↩", title: "Open"),
                    ShortcutHint(keys: "Esc", title: "Close")]
        case .utilityList:
            // Reminders, Scheduled, Drafts, Not Sent: a mail list, without the conversation keys E and H.
            return [ShortcutHint(keys: "C", title: "Compose"), ShortcutHint(keys: "/", title: "Search"),
                    ShortcutHint(keys: "⌘K", title: "Command")]
        case .approvals:
            // No mail keys here: E and H have no conversation to act on.
            return [ShortcutHint(keys: "↑↓", title: "Select"), ShortcutHint(keys: "⌘↩", title: "Send"),
                    ShortcutHint(keys: "⌘K", title: "Command")]
        }
    }

    /// The floating drawer wins (it has the keys while open), then compose over the event
    /// form, the form over Ask, Ask over search, search over the route; calendar when the work
    /// area is calendar.
    static func context(
        route: MailboxWorkspaceRoute, isCalendar: Bool, composeFocused: Bool, askFocused: Bool, calendarFormOpen: Bool = false,
        calendarHasWeek: Bool = true, searchOpen: Bool = false, drawerOpen: Bool = false, isApprovals: Bool = false,
        isUtilityList: Bool = false
    ) -> HintContext {
        if drawerOpen { return .drawer }
        if composeFocused { return .compose }
        if calendarFormOpen { return .calendarForm }
        if askFocused { return .ask }
        if searchOpen { return .search }
        if isCalendar { return calendarHasWeek ? .calendar : .calendarUnavailable }
        if isApprovals { return .approvals }
        if isUtilityList { return .utilityList }
        switch route {
        case .list: return .list
        case .reader: return .conversation
        }
    }
}

extension EnvironmentValues {
    /// Whether the Mac's floating drawer is over the window: the list header's drawer button
    /// steps aside.
    @Entry var mailDrawerOverlayShown = false
}

/// A one-line strip of keycap chips and titles, "·" between hints, with an optional status
/// line ("Updating 1,240 of 8,300", "Marking 1,240 Done…") at the trailing end in secondary
/// text. With no hints (hidden in Settings › General) it shows the status alone. While the
/// keyboard tour runs, its coaching line takes the hints' place (shown even with the hints
/// hidden), with Continue between steps and End Tour.
struct HintStrip: View {
    let hints: [ShortcutHint]
    let statusLine: String?
    let coach: TutorialCoachLine?
    var onContinue: (() -> Void)?
    var onEndTour: (() -> Void)?

    init(
        hints: [ShortcutHint], statusLine: String? = nil, coach: TutorialCoachLine? = nil,
        onContinue: (() -> Void)? = nil, onEndTour: (() -> Void)? = nil
    ) {
        self.hints = hints
        self.statusLine = statusLine
        self.coach = coach
        self.onContinue = onContinue
        self.onEndTour = onEndTour
    }

    /// What VoiceOver reads: the coaching line or the hints, then the status.
    var accessibilityText: String {
        let lead = coach.map { [$0.text] } ?? hints.map { "\($0.keys) \($0.title)" }
        return (lead + [statusLine].compactMap { $0 }).joined(separator: ", ")
    }

    var body: some View {
        if let coach {
            coachBody(coach)
        } else {
            hintsBody
        }
    }

    private var hintsBody: some View {
        HStack(spacing: 8) {
            // As many hints as fit, from the first: a narrow window loses the last ones whole,
            // never a clipped keycap.
            ViewThatFits(in: .horizontal) {
                ForEach(Array(stride(from: hints.count, through: 0, by: -1)), id: \.self) { count in
                    hintRow(hints.prefix(count))
                }
            }
            Spacer(minLength: 0)
            status
        }
        .hintStripChrome()
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(Text(accessibilityText))
        .accessibilityIdentifier("hintStrip")
    }

    private func hintRow(_ shown: ArraySlice<ShortcutHint>) -> some View {
        HStack(spacing: 8) {
            ForEach(Array(shown.enumerated()), id: \.offset) { index, hint in
                if index > 0 {
                    Text("·").foregroundStyle(.tertiary)
                }
                Keycap(hint.keys)
                Text(hint.title)
            }
        }
        .fixedSize()
    }

    private func coachBody(_ coach: TutorialCoachLine) -> some View {
        HStack(spacing: 8) {
            Image(systemName: "graduationcap.fill")
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .accessibilityHidden(true)
            HStack(spacing: 0) {
                ForEach(Array(coach.segments.enumerated()), id: \.offset) { _, segment in
                    switch segment {
                    case .text(let text): Text(text).foregroundStyle(.primary)
                    case .key(let key): Keycap(key)
                    }
                }
            }
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(Text(coach.text))
            .accessibilityIdentifier("hintStrip.coach.text")
            if coach.showsContinue {
                Text("·").foregroundStyle(.tertiary)
                Button(action: { onContinue?() }) {
                    HStack(spacing: 4) {
                        Keycap("↩")
                        Text(OnboardingCopy.Tutorial.continueTitle)
                    }
                }
                .buttonStyle(.plain)
                .accessibilityLabel(Text(OnboardingCopy.Tutorial.continueTitle))
                .accessibilityIdentifier("hintStrip.coach.continue")
            }
            Spacer(minLength: 0)
            status
            Button(action: { onEndTour?() }) {
                HStack(spacing: 4) {
                    if coach.escEndsTour { Keycap("Esc") }
                    Text(OnboardingCopy.Tutorial.endTour)
                }
            }
            .buttonStyle(.plain)
            .accessibilityLabel(Text(OnboardingCopy.Tutorial.endTour))
            .accessibilityIdentifier("hintStrip.coach.end")
        }
        .hintStripChrome()
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("hintStrip.coach")
        .onChange(of: coach.text, initial: true) { _, text in MailAnnouncement.post(text) }
    }

    @ViewBuilder
    private var status: some View {
        if let statusLine {
            Text(statusLine)
                .monospacedDigit()
                .layoutPriority(1)
        }
    }
}

#if os(macOS)
import AppKit

/// Reports whether the keyboard is inside the view it backs: the key window's first responder
/// sits within this view's frame. The Ask chat exposes no focus state of its own.
struct FocusWithinProbe: NSViewRepresentable {
    let onChange: (Bool) -> Void

    func makeNSView(context: Context) -> ProbeView {
        let view = ProbeView()
        view.onChange = onChange
        return view
    }

    func updateNSView(_ view: ProbeView, context: Context) {
        view.onChange = onChange
    }

    static func dismantleNSView(_ view: ProbeView, coordinator: ()) {
        view.stop()
        view.onChange(false)
    }

    final class ProbeView: NSView {
        var onChange: (Bool) -> Void = { _ in }
        private var observation: NSKeyValueObservation?
        private var tokens: [NSObjectProtocol] = []
        private var last = false

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            stop()
            guard let window else { return }
            observation = window.observe(\.firstResponder, options: [.new]) { [weak self] _, _ in
                MainActor.assumeIsolated { self?.evaluate() }
            }
            for name in [NSWindow.didBecomeKeyNotification, NSWindow.didResignKeyNotification] {
                tokens.append(NotificationCenter.default.addObserver(
                    forName: name, object: window, queue: .main
                ) { [weak self] _ in MainActor.assumeIsolated { self?.evaluate() } })
            }
            evaluate()
        }

        func stop() {
            observation = nil
            tokens.forEach(NotificationCenter.default.removeObserver)
            tokens = []
        }

        private func evaluate() {
            var inside = false
            if let window, window.isKeyWindow, let responder = window.firstResponder as? NSView {
                let mine = convert(bounds, to: nil)
                let theirs = responder.convert(responder.bounds, to: nil)
                inside = mine.contains(CGPoint(x: theirs.midX, y: theirs.midY))
            }
            guard inside != last else { return }
            last = inside
            onChange(inside)
        }
    }
}
#endif
