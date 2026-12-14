#if os(macOS)
import AppKit
#endif
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import SwiftUI

/// One entry in the meeting link menu.
enum CalendarMeetingMenuItem: Equatable, Identifiable {
    case choice(CalendarMeetingChoice)
    /// No saved personal meeting link yet: the form asks for one.
    case addZoomLink

    var id: String { title }
    var title: String {
        switch self {
        case .choice(.none): "No meeting link"
        case .choice(.googleMeet): "Google Meet"
        case .choice(.zoom): "My meeting link"
        case .addZoomLink: "Add meeting link…"
        }
    }

    static func items(choices: [CalendarMeetingChoice], hasZoomLink: Bool) -> [CalendarMeetingMenuItem] {
        choices.map { $0 == .zoom && !hasZoomLink ? .addZoomLink : .choice($0) }
    }
}

#if os(macOS)
/// The form's own keys. Read with Command applied, which gives the Latin key on a Ukrainian or
/// Russian layout (`byApplyingModifiers: []` gives the Cyrillic one there).
enum CalendarFormKeyCommand: Equatable {
    case save, cancel, escape

    static func resolve(_ event: NSEvent) -> CalendarFormKeyCommand? {
        guard event.type == .keyDown, !event.isARepeat else { return nil }
        let held = event.modifierFlags.intersection([.command, .shift, .option, .control])
        switch event.keyCode {
        case 36, 76: return held == [.command] ? .save : nil
        case 53: return held.isEmpty ? .escape : nil
        default:
            // The comma key by its code as well, for layouts whose Command letters differ.
            guard held == [.command, .shift] else { return nil }
            return event.keyCode == 43 || event.characters(byApplyingModifiers: [.command]) == "," ? .cancel : nil
        }
    }
}

/// Watches the keys of the window the form is in, ahead of its text fields.
private struct CalendarFormKeys: NSViewRepresentable {
    let perform: (CalendarFormKeyCommand) -> Void

    func makeNSView(context: Context) -> KeyView {
        let view = KeyView()
        view.perform = perform
        return view
    }
    func updateNSView(_ view: KeyView, context: Context) { view.perform = perform }
    static func dismantleNSView(_ view: KeyView, coordinator: ()) { view.stop() }

    final class KeyView: NSView {
        var perform: (CalendarFormKeyCommand) -> Void = { _ in }
        private var monitor: Any?

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            stop()
            guard window != nil else { return }
            monitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
                guard let command = CalendarFormKeyCommand.resolve(event) else { return event }
                // Esc in the middle of IME composition belongs to the composition.
                let composing = MainActor.assumeIsolated { (NSApp.keyWindow?.firstResponder as? NSTextView)?.hasMarkedText() == true }
                if composing, command == .escape { return event }
                // The window behind the popover counts: a click there leaves the form open.
                let swallowed = MainActor.assumeIsolated { () -> Bool in
                    guard let self, let window = self.window, let key = NSApp.keyWindow,
                          key === window || key === window.parent else { return false }
                    self.perform(command)
                    return true
                }
                return swallowed ? nil : event
            }
        }

        func stop() {
            if let monitor { NSEvent.removeMonitor(monitor) }
            monitor = nil
        }
    }
}

#endif

/// The event form on both apps: title, guests, time, meeting link, location, notes and calendar,
/// one row per field with a leading symbol. The Mac shows it in the week's slot popover (and
/// B's), with Cancel and Save under the fields and its own keys; the iPhone in a sheet, a
/// grouped form with Cancel and Save in the top bar. A changed form can't be swiped away, and
/// Cancel asks only when something changed. What it says comes from `CalendarEventFormPresenter`.
struct CalendarEventForm: View {
    private enum Field: Hashable { case title, location, notes, zoomLink }

    @ObservedObject var model: CalendarEventCreateModel
    let suggestions: RecipientSuggestionProvider
    @FocusState private var focus: Field?
    @State private var addingZoomLink = false
    @State private var typedZoomLink = ""
    @State private var timedStart: (hour: Int, minute: Int)?
    #if os(macOS)
    /// The date chip whose calendar is open.
    @State private var pickingDate: DateChip?
    private enum DateChip: Hashable { case start, end }
    #endif

    static let width: CGFloat = 380
    /// The tallest the Mac's form gets before its fields scroll (many guests, long notes).
    static let maxHeight: CGFloat = 560

    private var presenter: CalendarEventFormPresenter { CalendarEventFormPresenter(timezoneID: model.draft.timezoneID) }
    private var zone: TimeZone { presenter.zone }
    private var calendar: Calendar { presenter.calendar }

    var body: some View {
        shell
            .interactiveDismissDisabled(model.isDirty || model.phase == .submitting)
            .accessibilityIdentifier("calendar.create.form")
            .onAppear {
                model.reloadPreferences()
                #if os(macOS)
                focus = .title
                #else
                if model.draft.title.isEmpty { focus = .title }
                #endif
            }
            .onChange(of: model.message) { _, message in
                if let message { MailAnnouncement.post(message) }
            }
    }

    // MARK: Shells

    #if os(macOS)
    private var shell: some View {
        VStack(alignment: .leading, spacing: 0) {
            // As tall as what it holds, up to `maxHeight`; past that the fields scroll.
            ViewThatFits(in: .vertical) {
                fields
                ScrollView { fields }.scrollIndicators(.automatic)
            }
            footer
        }
        .frame(width: Self.width, alignment: .topLeading)
        .frame(maxHeight: Self.maxHeight)
        .background(PlainpostTokens.Palette.warmPanel)
        .background(CalendarFormKeys(perform: perform))
        .accessibilityElement(children: .contain)
    }

    private var fields: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let source = model.draft.sourceEmail {
                emailChip(source).padding(.bottom, PlainpostTokens.Spacing.s)
            }
            titleField.padding(.bottom, Metrics.rowSpacing)
            VStack(alignment: .leading, spacing: Metrics.rowSpacing) {
                row("person.2") { guestField }
                row("clock") { timeRows }
                row("video") { meetingRow }
                row("mappin") { locationField }
                row("text.alignleft") { notesField }
                row("calendar") { calendarMenu }
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xl)
        .padding(.top, PlainpostTokens.Spacing.xl)
        .padding(.bottom, PlainpostTokens.Spacing.l)
    }

    private func perform(_ command: CalendarFormKeyCommand) {
        switch command {
        case .save:
            model.commitAndSave()
        case .cancel:
            model.cancelByKey()
        case .escape:
            // Esc closes the suggestions first, and backs out of the question.
            if model.closeGuestSuggestions?() == true { return }
            if model.showDiscardConfirmation { model.keepEditing() } else { model.cancel() }
        }
    }
    #else
    private var shell: some View {
        NavigationStack {
            Form {
                if model.openedBehind {
                    Section {
                        Label("The message you tapped is open behind this form.", systemImage: "envelope")
                            .font(PlainpostTokens.Typography.footnote)
                            .accessibilityIdentifier("calendar.create.openedBehind")
                    }
                }
                if let message = model.message {
                    Section {
                        StatusMessage(.warning, message, size: .compact)
                            .accessibilityIdentifier("calendar.create.message")
                    }
                }
                Section {
                    if let source = model.draft.sourceEmail { emailChip(source) }
                    titleField.submitLabel(.done)
                    row("person.2") { guestField }
                }
                Section { timeRows }
                Section {
                    row("video") { meetingRow }
                    row("mappin") { locationField }
                    row("text.alignleft") { notesField }
                    row("calendar") { calendarMenu }
                }
            }
            .navigationTitle("New event")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { model.cancel() }
                        .accessibilityIdentifier("calendar.create.cancel")
                }
                ToolbarItem(placement: .confirmationAction) {
                    if model.phase == .submitting {
                        ProgressView()
                    } else {
                        Button("Save") { model.commitAndSave() }
                            .disabled(!model.canSave && !model.hasTypedGuest)
                            .accessibilityIdentifier("calendar.create.save")
                    }
                }
            }
            // An alert: a dialog from the toolbar shows as a popover, with no Keep Editing in it.
            .alert("Discard this event?", isPresented: $model.showDiscardConfirmation) {
                Button("Discard", role: .destructive) { model.discard() }
                Button("Keep Editing", role: .cancel) { model.keepEditing() }
            }
        }
    }
    #endif

    // MARK: Rows, shared

    /// The row metrics: the Mac's compact popover, the iPhone's grouped form.
    private enum Metrics {
        #if os(macOS)
        static let glyphColumn: CGFloat = 18
        static let glyphFont = PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s)
        static let titleFont = PlainpostTokens.Typography.pageTitle
        static let notesLines = 1...10
        #else
        static let glyphColumn: CGFloat = 22
        static let glyphFont = PlainpostTokens.Typography.body
        static let titleFont = PlainpostTokens.Typography.sheetTitle
        static let notesLines = 2...10
        #endif
        static let glyphGap = PlainpostTokens.Spacing.m
        static let rowSpacing = PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs
        static let chipSpacing = PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs
    }

    private func row<Content: View>(_ symbol: String, @ViewBuilder content: () -> Content) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: Metrics.glyphGap) {
            Image(systemName: symbol)
                .font(Metrics.glyphFont)
                .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                .frame(width: Metrics.glyphColumn)
                .accessibilityHidden(true)
            content().frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private var titleField: some View {
        TextField("Title", text: $model.draft.title, prompt: Text("Add title"))
            .plainpostTextField(.plain)
            .font(Metrics.titleFont)
            .focused($focus, equals: .title)
            .accessibilityLabel("Title")
            .accessibilityIdentifier("calendar.create.title")
    }

    private var guestField: some View {
        CalendarGuestField(guests: $model.draft.guests, suggestions: suggestions, model: model)
    }

    private var locationField: some View {
        TextField("Location", text: $model.draft.location, prompt: Text("Add location"))
            .plainpostTextField(.plain)
            .focused($focus, equals: .location)
            .accessibilityLabel("Location")
            .accessibilityIdentifier("calendar.create.location")
    }

    private var notesField: some View {
        TextField("Notes", text: $model.draft.notes, prompt: Text("Add notes"), axis: .vertical)
            .plainpostTextField(.plain)
            .lineLimit(Metrics.notesLines)
            .focused($focus, equals: .notes)
            .accessibilityLabel("Notes")
            .accessibilityIdentifier("calendar.create.notes")
    }

    /// The email the event came from: a soft chip on the Mac, a row in the iPhone's form.
    private func emailChip(_ source: CalendarEventSourceEmail) -> some View {
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            Image(systemName: "envelope").accessibilityHidden(true)
            Text(CalendarEventFormPresenter.emailChipTitle(source)).lineLimit(1)
            #if os(iOS)
            Spacer(minLength: 0)
            #endif
            Button { model.draft.sourceEmail = nil } label: {
                Image(systemName: "xmark")
                    #if os(iOS)
                    .frame(minWidth: PlainpostTokens.Metrics.hitTarget - PlainpostTokens.Spacing.m, minHeight: PlainpostTokens.Metrics.hitTarget - PlainpostTokens.Spacing.m)
                    #endif
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Remove the link to this email")
        }
        .font(PlainpostTokens.Typography.footnote)
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        #if os(macOS)
        .padding(.horizontal, PlainpostTokens.Spacing.s)
        .padding(.vertical, PlainpostTokens.Spacing.xxs + 1)
        .background(PlainpostTokens.Palette.keycapFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.chip, style: .continuous))
        #endif
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("calendar.create.emailChip")
    }

    // MARK: Time

    private var startBinding: Binding<Date> {
        Binding(get: { model.draft.start }, set: { model.draft.moveStart(to: $0) })
    }
    private var endBinding: Binding<Date> {
        Binding(get: { model.draft.end }, set: { model.draft.end = $0 })
    }
    /// An all-day end is exclusive; the form shows the last day.
    private var lastDayBinding: Binding<Date> {
        Binding(
            get: { presenter.lastDay(forEnd: model.draft.end) },
            set: { model.draft.end = presenter.end(forLastDay: $0) }
        )
    }
    private var allDayBinding: Binding<Bool> {
        Binding(get: { model.draft.isAllDay }, set: { allDay in
            if allDay { timedStart = presenter.timedStart(of: model.draft.start) }
            model.draft.setAllDay(allDay, restoring: timedStart)
        })
    }

    @ViewBuilder private var zoneCaption: some View {
        if let caption = presenter.zoneCaption() {
            Text(caption).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText)
        }
    }

    #if os(macOS)
    /// "Fri, 6 Nov · 23:30 – 00:00" on one line; a second line only when it ends on another day.
    private var timeRows: some View {
        let spansDays = model.draft.spansDays
        return VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            HStack(spacing: Metrics.chipSpacing) {
                dateChip(startBinding, .start, "calendar.create.start", label: "Start date")
                if !model.draft.isAllDay {
                    timeField(startBinding, "calendar.create.startTime", label: "Start time")
                    if !spansDays {
                        dash
                        timeField(endBinding, "calendar.create.end", label: "End time")
                    }
                } else if spansDays {
                    dash
                    dateChip(lastDayBinding, .end, "calendar.create.end", label: "Last day")
                }
            }
            if !model.draft.isAllDay, spansDays {
                HStack(spacing: Metrics.chipSpacing) {
                    dateChip(endBinding, .end, "calendar.create.endDate", label: "End date")
                    timeField(endBinding, "calendar.create.end", label: "End time")
                }
            }
            HStack(spacing: PlainpostTokens.Spacing.l) {
                Toggle("All day", isOn: allDayBinding)
                    .toggleStyle(.checkbox)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityIdentifier("calendar.create.allDay")
                repeatMenu
            }
            .font(PlainpostTokens.Typography.callout)
            .padding(.top, PlainpostTokens.Spacing.xxs)
            zoneCaption
        }
    }

    private var dash: some View {
        Text("–").foregroundStyle(PlainpostTokens.Palette.tertiaryText).accessibilityHidden(true)
    }

    /// The day as words on a soft chip; a click opens the month to pick from.
    private func dateChip(_ selection: Binding<Date>, _ chip: DateChip, _ identifier: String, label: String) -> some View {
        Button { pickingDate = chip } label: {
            Text(presenter.dayTitle(selection.wrappedValue))
                .monospacedDigit()
                .formChip()
        }
        .buttonStyle(.plain)
        .accessibilityLabel(label)
        .accessibilityValue(presenter.dayTitle(selection.wrappedValue))
        .accessibilityIdentifier(identifier)
        .popover(isPresented: Binding(get: { pickingDate == chip }, set: { if !$0 { pickingDate = nil } }), arrowEdge: .bottom) {
            DatePicker(label, selection: Binding(get: { selection.wrappedValue }, set: {
                selection.wrappedValue = $0
                pickingDate = nil
            }), displayedComponents: .date)
            .labelsHidden()
            .datePickerStyle(.graphical)
            .environment(\.timeZone, zone)
            .environment(\.calendar, calendar)
            .padding(PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
        }
    }

    /// A time on the same soft chip, picked from quarter hours; an end lists each one's length.
    private func timeField(_ selection: Binding<Date>, _ identifier: String, label: String) -> some View {
        let isEnd = identifier == "calendar.create.end"
        let value = selection.wrappedValue
        let choices = isEnd
            ? CalendarTimeChoices.ends(after: model.draft.start, current: value)
            : CalendarTimeChoices.starts(current: value, calendar: calendar)
        return Menu {
            ForEach(choices, id: \.self) { time in
                let title = isEnd
                    ? "\(presenter.timeTitle(time))  (\(CalendarTimeChoices.durationTitle(from: model.draft.start, to: time)))"
                    : presenter.timeTitle(time)
                Toggle(title, isOn: Binding(get: { time == value }, set: { if $0 { selection.wrappedValue = time } }))
            }
        } label: {
            Text(presenter.timeTitle(value)).monospacedDigit().formChip()
        }
        .formMenu()
        .accessibilityLabel(label)
        .accessibilityValue(presenter.timeTitle(value))
        .accessibilityIdentifier(identifier)
    }

    private var repeatMenu: some View {
        let choices = model.draft.repeatChoices(calendar: calendar)
        return Menu {
            ForEach(choices, id: \.0) { choice in
                Button(choice.1) { model.draft.repeat = choice.0 }
            }
        } label: {
            FormMenuLabel(title: choices.first { $0.0 == model.draft.repeat }?.1 ?? "Does not repeat", isQuiet: true)
        }
        .formMenu()
        .accessibilityLabel("Repeat")
        .accessibilityIdentifier("calendar.create.repeat")
    }
    #else
    /// The times in words, All day, the system's date and time pickers, and Repeat.
    @ViewBuilder
    private var timeRows: some View {
        row("clock") {
            Text(presenter.summary(model.draft))
                .font(PlainpostTokens.Typography.callout.weight(.medium))
                .accessibilityIdentifier("calendar.create.summary")
        }
        Toggle("All day", isOn: allDayBinding).accessibilityIdentifier("calendar.create.allDay")
        if model.draft.isAllDay {
            picker("Starts", startBinding, .date, "calendar.create.start")
            picker("Last day", lastDayBinding, .date, "calendar.create.end")
        } else {
            picker("Starts", startBinding, [.date, .hourAndMinute], "calendar.create.startTime")
            picker("Ends", endBinding, [.date, .hourAndMinute], "calendar.create.end")
        }
        repeatMenu
        zoneCaption
    }

    private func picker(_ label: String, _ selection: Binding<Date>, _ components: DatePicker.Components, _ identifier: String) -> some View {
        DatePicker(label, selection: selection, displayedComponents: components)
            .environment(\.timeZone, zone)
            .environment(\.calendar, calendar)
            .accessibilityIdentifier(identifier)
    }

    private var repeatMenu: some View {
        let choices = model.draft.repeatChoices(calendar: calendar)
        return Menu {
            ForEach(choices, id: \.0) { choice in
                Button(choice.1) { model.draft.repeat = choice.0 }
            }
        } label: {
            LabeledContent("Repeat", value: choices.first { $0.0 == model.draft.repeat }?.1 ?? "Does not repeat")
        }
        .foregroundStyle(PlainpostTokens.Palette.primaryText)
        .accessibilityIdentifier("calendar.create.repeat")
    }
    #endif

    // MARK: Meeting link and calendar

    #if os(iOS)
    private static let meetingDetailLines = 2
    #else
    private static let meetingDetailLines = 1
    #endif

    private var meetingRow: some View {
        let title = CalendarMeetingMenuItem.choice(model.draft.meeting).title
        return VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            Menu {
                ForEach(CalendarMeetingMenu.items(for: model)) { item in
                    Button(item.title) { choose(item) }
                }
            } label: {
                FormMenuLabel(title: title, isQuiet: model.draft.meeting == .none)
            }
            .formMenu()
            .accessibilityLabel("Meeting link")
            .accessibilityValue(title)
            .accessibilityIdentifier("calendar.create.meeting")
            if addingZoomLink { zoomLinkField }
            if let detail = CalendarEventFormPresenter.meetingDetail(model.draft.meeting, zoomLink: model.zoomLink) {
                Text(detail)
                    .font(PlainpostTokens.Typography.caption)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    // One line on the Mac's wide form, two on an iPhone's narrow one.
                    .lineLimit(Self.meetingDetailLines)
                    .truncationMode(.middle)
            }
        }
    }

    private func choose(_ item: CalendarMeetingMenuItem) {
        switch item {
        case .choice(let choice):
            model.draft.meeting = choice
            addingZoomLink = false
        case .addZoomLink:
            addingZoomLink = true
            #if os(macOS)
            // Once the menu has closed and given the keys back.
            Task {
                try? await Task.sleep(for: .milliseconds(100))
                focus = .zoomLink
            }
            #else
            focus = .zoomLink
            #endif
        }
    }

    /// Added here, used by this event, and remembered when it is saved.
    private var zoomLinkField: some View {
        let problem = CalendarMeetingSettingsModel.zoomLinkProblem(typedZoomLink)
        let add = { if model.useZoomLink(typedZoomLink) { addingZoomLink = false } }
        return VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                TextField("Personal meeting link", text: $typedZoomLink, prompt: Text(CalendarMeetingSettingsModel.linkPrompt))
                    .plainpostFieldKind(.url)
                    .plainpostTextField(.boxed, isFocused: focus == .zoomLink, isInvalid: problem != nil)
                    .focused($focus, equals: .zoomLink)
                    .onSubmit { add() }
                    .accessibilityLabel("Personal meeting link")
                    .accessibilityIdentifier("calendar.create.zoomLink")
                Button("Add") { add() }
                    .buttonStyle(.plainpost(.secondary, size: .small))
                    .disabled(problem != nil || typedZoomLink.isEmpty)
                    .accessibilityIdentifier("calendar.create.zoomAdd")
            }
            if let problem {
                StatusMessage(.warning, problem, size: .compact).accessibilityIdentifier("calendar.create.zoomLinkMessage")
            }
        }
    }

    private var calendarMenu: some View {
        Menu {
            ForEach(CalendarEventFormPresenter.calendarGroups(model.calendars)) { group in
                Section(group.title) {
                    ForEach(group.choices) { choice in
                        Button(choice.collection.name) { model.choose(choice) }
                    }
                }
            }
        } label: {
            FormMenuLabel(
                title: model.chosenCalendar?.name ?? CalendarEventFormPresenter.chooseCalendar,
                dot: model.chosenCalendar.map { CalendarEventColor.color($0.color) }
            )
        }
        .formMenu()
        .accessibilityLabel("Calendar")
        .accessibilityValue(model.chosenCalendar?.name ?? "")
        .accessibilityIdentifier("calendar.create.calendar")
    }

    // MARK: Footer

    #if os(macOS)
    @ViewBuilder
    private var footer: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            if let message = model.message {
                StatusMessage(.warning, message, size: .compact)
                    .accessibilityIdentifier("calendar.create.message")
            }
            if model.showDiscardConfirmation {
                HStack(spacing: PlainpostTokens.Spacing.s) {
                    Text("Discard this event?").font(PlainpostTokens.Typography.callout)
                    Spacer()
                    Button("Keep Editing") { model.keepEditing() }
                        .buttonStyle(.plainpost(.secondary, size: .small))
                    Button("Discard", role: .destructive) { model.discard() }
                        .buttonStyle(.plainpost(.destructive, size: .small))
                        .accessibilityIdentifier("calendar.create.discard")
                }
            } else {
                HStack(spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
                    if model.phase == .submitting { ProgressView().controlSize(.small) }
                    Spacer()
                    // Esc cancels (⌘⇧, still does, from anywhere in the form).
                    Button { model.cancel() } label: { keyed("Cancel", keys: "esc") }
                        .buttonStyle(.plainpost(.quiet))
                        .accessibilityLabel("Cancel")
                        .accessibilityIdentifier("calendar.create.cancel")
                    Button { model.commitAndSave() } label: { keyed("Save", keys: "⌘↩") }
                        .buttonStyle(.plainpost(.primary))
                        .disabled(!model.canSave && !model.hasTypedGuest)
                        .accessibilityLabel("Save")
                        .accessibilityIdentifier("calendar.create.save")
                }
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xl)
        .padding(.vertical, PlainpostTokens.Spacing.m)
        .background(alignment: .top) {
            Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1)
        }
    }

    private func keyed(_ title: String, keys: String) -> some View {
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            Text(title)
            Text(keys).font(PlainpostTokens.Typography.caption).opacity(0.6)
        }
    }
    #endif
}

/// A form menu's face: its value in the body text (secondary while it's the default), a small
/// chevron after it, and an optional colour dot before it (the calendar's).
private struct FormMenuLabel: View {
    let title: String
    var dot: Color?
    var isQuiet = false

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            if let dot { Circle().fill(dot).frame(width: PlainpostTokens.Spacing.s, height: PlainpostTokens.Spacing.s).accessibilityHidden(true) }
            Text(title).foregroundStyle(isQuiet ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText)
            Image(systemName: "chevron.up.chevron.down")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                .accessibilityHidden(true)
        }
        .contentShape(Rectangle())
    }
}

private extension View {
    /// A menu showing its own label as-is: no bezel, no accent tint, no second indicator.
    func formMenu() -> some View {
        menuStyle(.button)
            .buttonStyle(.plain)
            .menuIndicator(.hidden)
            #if os(macOS)
            .fixedSize()
            #endif
    }

    /// The date's soft chip.
    func formChip() -> some View {
        padding(.horizontal, PlainpostTokens.Spacing.s)
            .frame(height: PlainpostTokens.Spacing.xxl)
            .background(PlainpostTokens.Palette.keycapFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.keycap, style: .continuous))
            .contentShape(Rectangle())
    }
}

enum CalendarMeetingMenu {
    @MainActor static func items(for model: CalendarEventCreateModel) -> [CalendarMeetingMenuItem] {
        CalendarMeetingMenuItem.items(choices: model.meetingChoices, hasZoomLink: model.hasZoomLink)
    }
}

/// The calendar creates' side of a window: their toasts go to the window's toast slot (`MailToasts.calendar`), and
/// the form's comings and goings to the host.
struct CalendarCreateToastHost: View {
    @ObservedObject var coordinator: CalendarCreateCoordinator
    /// The window's toasts.
    let toasts: MailToastFeed
    /// The form opened or closed, for the hint strip.
    let formChanged: (Bool) -> Void
    /// No calendar turned up for the open form.
    let noticeChanged: (String?) -> Void
    /// Open asked for an event: the window shows Calendar.
    let showCalendar: () -> Void

    var body: some View {
        // Something to hang the changes on.
        Color.clear.frame(width: 0, height: 0)
            .accessibilityHidden(true)
            .onAppear { toasts.follow(calendar: coordinator) }
            .onDisappear { toasts.follow(calendar: nil) }
            .onChange(of: ObjectIdentifier(coordinator)) { _, _ in toasts.follow(calendar: coordinator) }
            .onChange(of: coordinator.form != nil, initial: true) { _, open in formChanged(open) }
            .onChange(of: coordinator.notice) { _, notice in noticeChanged(notice) }
            .onChange(of: coordinator.openRequest != nil) { _, requested in if requested { showCalendar() } }
            .onChange(of: coordinator.formWeekRequest != nil) { _, requested in if requested { showCalendar() } }
    }
}
