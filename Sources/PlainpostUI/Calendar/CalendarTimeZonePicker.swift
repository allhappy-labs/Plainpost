import Foundation
import PlainpostCalendarPresentation
import SwiftUI

/// A time zone the calendar can show its days in: "Berlin", "Europe", "GMT+1".
struct CalendarTimeZoneOption: Identifiable, Equatable {
    /// The IANA identifier: "Europe/Berlin".
    let id: String
    /// The city, as people search for it: "Buenos Aires".
    let city: String
    /// Where the city is: "America · Argentina".
    let region: String
    /// Its offset now: "GMT+1", "GMT+5:30", "GMT".
    let offset: String
    /// What the zone is called besides: "Central European Time", "CET".
    let names: [String]
}

/// The time zone picker's list (both apps): the device's zone on top, the zones picked lately next, then every zone by
/// its city, each with its offset; a search narrows all three.
enum CalendarTimeZoneList {
    struct Sections: Equatable {
        var device: CalendarTimeZoneOption?
        var recents: [CalendarTimeZoneOption] = []
        var all: [CalendarTimeZoneOption] = []
        var isEmpty: Bool { device == nil && recents.isEmpty && all.isEmpty }
    }

    /// The zones the Node and the core take (`CalendarTimeZone.named`): Foundation's offset names left out.
    static let identifiers: [String] = TimeZone.knownTimeZoneIdentifiers.filter { CalendarTimeZone.named($0) != nil }

    static func sections(query: String, device: String, recents: [String], at date: Date, identifiers: [String] = identifiers, locale: Locale = .autoupdatingCurrent) -> Sections {
        let terms = query.split(whereSeparator: \.isWhitespace).map(String.init)
        func matching(_ id: String) -> CalendarTimeZoneOption? {
            guard let option = option(id, at: date, locale: locale), matches(option, terms) else { return nil }
            return option
        }
        var shown: Set<String> = [device]
        var result = Sections(device: matching(device))
        result.recents = recents.filter { shown.insert($0).inserted }.compactMap(matching)
        result.all = identifiers.filter { !shown.contains($0) }.compactMap(matching).sorted {
            switch $0.city.localizedStandardCompare($1.city) {
            case .orderedSame: $0.id < $1.id
            case let order: order == .orderedAscending
            }
        }
        return result
    }

    static func option(_ id: String, at date: Date, locale: Locale = .autoupdatingCurrent) -> CalendarTimeZoneOption? {
        guard let zone = CalendarTimeZone.named(id) else { return nil }
        let parts = id.split(separator: "/").map { $0.replacingOccurrences(of: "_", with: " ") }
        let city = parts.last ?? id
        let region = parts.dropLast().joined(separator: " · ")
        let names = [
            zone.localizedName(for: .generic, locale: locale), zone.localizedName(for: .standard, locale: locale),
            zone.localizedName(for: .daylightSaving, locale: locale), zone.abbreviation(for: date),
        ].compactMap { $0 }
        return .init(id: id, city: city, region: region, offset: offset(zone, at: date), names: names)
    }

    /// "GMT+1", "GMT-3", "GMT+5:30", "GMT": the zone's offset at the date.
    static func offset(_ zone: TimeZone, at date: Date) -> String {
        let seconds = zone.secondsFromGMT(for: date)
        guard seconds != 0 else { return "GMT" }
        let minutes = abs(seconds) / 60
        let sign = seconds < 0 ? "-" : "+"
        return "GMT" + sign + (minutes % 60 == 0 ? "\(minutes / 60)" : String(format: "%d:%02d", minutes / 60, minutes % 60))
    }

    /// Every word of the search is in the city, the region, the identifier, the offset or a name of the zone.
    private static func matches(_ option: CalendarTimeZoneOption, _ terms: [String]) -> Bool {
        guard !terms.isEmpty else { return true }
        let haystack = ([option.city, option.region, option.id, option.offset] + option.names).joined(separator: " ")
        return terms.allSatisfy { haystack.range(of: $0, options: [.caseInsensitive, .diacriticInsensitive]) != nil }
    }

    /// The label over the hours' gutter, the zone's short name: "GMT+1", "PST".
    static func label(_ zone: TimeZone, at date: Date) -> String {
        zone.abbreviation(for: date) ?? offset(zone, at: date)
    }

    /// What VoiceOver reads for the label: "Time zone, Central European Standard Time".
    static func accessibilityLabel(_ zone: TimeZone, at date: Date, locale: Locale = .autoupdatingCurrent) -> String {
        "Time zone, " + (zone.localizedName(for: zone.isDaylightSavingTime(for: date) ? .daylightSaving : .standard, locale: locale) ?? zone.identifier)
    }
}

/// Where the calendar's chosen zone and the zones picked lately are remembered, beside the remembered view
/// (`CalendarViewMode.storageKey`). A store without defaults keeps them in memory (previews, tests).
@MainActor
final class CalendarTimeZonePreference {
    static let chosenKey = "Plainpost.calendar.timeZone"
    static let recentsKey = "Plainpost.calendar.timeZone.recents"
    static let recentsKept = 5
    static let standard = CalendarTimeZonePreference(defaults: .standard)

    private let defaults: UserDefaults?
    private var memory: [String: Any] = [:]

    init(defaults: UserDefaults?) { self.defaults = defaults }
    static func transient() -> CalendarTimeZonePreference { .init(defaults: nil) }

    /// nil: never chosen; "": the device's zone, chosen; else the zone chosen.
    var stored: String? { value(Self.chosenKey) as? String }
    /// The zones picked lately, the latest first.
    var recents: [String] { (value(Self.recentsKey) as? [String]) ?? [] }

    /// A zone chosen (nil: the device's). A zone goes first among the recent ones.
    func choose(_ zone: String?) {
        set(zone ?? "", for: Self.chosenKey)
        guard let zone else { return }
        set(Array(([zone] + recents.filter { $0 != zone }).prefix(Self.recentsKept)), for: Self.recentsKey)
    }

    private func value(_ key: String) -> Any? { defaults.map { $0.object(forKey: key) } ?? memory[key] }
    private func set(_ value: Any, for key: String) {
        if let defaults { defaults.set(value, forKey: key) } else { memory[key] = value }
    }
}

/// The zone over a grid's hour gutter, as a button: it opens the time zone picker (a sheet on the iPhone, a popover
/// on the Mac).
struct CalendarZoneButton: View {
    @ObservedObject var model: CalendarWeekViewModel
    let date: Date
    let width: CGFloat
    var isDesktop = false

    var body: some View {
        let zone = model.calendar.timeZone
        Button { model.isChoosingTimeZone = true } label: {
            Text(CalendarTimeZoneList.label(zone, at: date))
                .font(isDesktop ? PlainpostTokens.Typography.caption : .caption)
                .foregroundStyle(isDesktop ? PlainpostTokens.Palette.tertiaryText : .secondary)
                .lineLimit(1)
                .minimumScaleFactor(isDesktop ? 0.8 : 0.6)
                .padding(.horizontal, isDesktop ? 0 : 2)
                .frame(width: isDesktop ? width - 8 : width, alignment: isDesktop ? .trailing : .center)
                .padding(.trailing, isDesktop ? PlainpostTokens.Spacing.s : 0)
                .frame(minHeight: isDesktop ? 0 : 32)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(CalendarTimeZoneList.accessibilityLabel(zone, at: date))
        .accessibilityHint("Changes the calendar's time zone")
        .calendarIdentifier("calendar.timezone.button")
        #if os(macOS)
        .help("Time zone: " + zone.identifier.replacingOccurrences(of: "_", with: " "))
        .popover(isPresented: $model.isChoosingTimeZone, arrowEdge: .bottom) { CalendarTimeZonePicker(model: model) }
        #endif
    }
}

/// The time zone picker (both apps): a search over the device's zone, the recent ones and all zones.
struct CalendarTimeZonePicker: View {
    @ObservedObject var model: CalendarWeekViewModel
    @State private var query = ""
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        let device = TimeZone.current.identifier
        let sections = CalendarTimeZoneList.sections(query: query, device: device, recents: model.timeZoneRecents, at: model.now)
        #if os(iOS)
        NavigationStack {
            list(sections)
                .searchable(text: $query, placement: .navigationBarDrawer(displayMode: .always), prompt: "City or time zone")
                .navigationTitle("Time Zone")
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .confirmationAction) {
                        Button("Done") { dismiss() }.accessibilityIdentifier("calendar.timezone.done")
                    }
                }
        }
        #else
        VStack(spacing: 0) {
            TextField("City or time zone", text: $query)
                .textFieldStyle(.roundedBorder)
                .padding(PlainpostTokens.Spacing.m)
                .accessibilityIdentifier("calendar.timezone.search")
            Divider()
            list(sections)
        }
        .frame(width: 340, height: 440)
        #endif
    }

    private func list(_ sections: CalendarTimeZoneList.Sections) -> some View {
        List {
            if let device = sections.device {
                Section {
                    row(device, title: "Use device time zone", subtitle: "Device · " + device.id.replacingOccurrences(of: "_", with: " "), isSelected: model.usesDeviceTimeZone || model.timezoneID == device.id) {
                        model.chooseTimeZone(nil)
                    }
                    .accessibilityIdentifier("calendar.timezone.device")
                }
            }
            if !sections.recents.isEmpty {
                Section("Recent") {
                    ForEach(sections.recents) { option in zoneRow(option) }
                }
            }
            if !sections.all.isEmpty {
                Section("All Time Zones") {
                    ForEach(sections.all) { option in zoneRow(option) }
                }
            }
            if sections.isEmpty {
                Text("No time zone matches “\(query)”").foregroundStyle(.secondary)
            }
        }
        #if os(macOS)
        .listStyle(.plain)
        #endif
        .accessibilityIdentifier("calendar.timezone.picker")
    }

    private func zoneRow(_ option: CalendarTimeZoneOption) -> some View {
        row(option, title: option.city, subtitle: option.region, isSelected: !model.usesDeviceTimeZone && model.timezoneID == option.id) {
            model.chooseTimeZone(option.id)
        }
        .accessibilityIdentifier("calendar.timezone.option." + option.id)
    }

    private func row(_ option: CalendarTimeZoneOption, title: String, subtitle: String, isSelected: Bool, choose: @escaping () -> Void) -> some View {
        Button {
            choose()
            #if os(iOS)
            dismiss()
            #endif
        } label: {
            HStack(spacing: PlainpostTokens.Spacing.m) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(title).foregroundStyle(PlainpostTokens.Palette.primaryText)
                    if !subtitle.isEmpty { Text(subtitle).font(.footnote).foregroundStyle(.secondary) }
                }
                Spacer(minLength: PlainpostTokens.Spacing.s)
                Text(option.offset).font(.footnote.monospacedDigit()).foregroundStyle(.secondary)
                Image(systemName: "checkmark")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.accent)
                    .opacity(isSelected ? 1 : 0)
                    .accessibilityHidden(true)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
    }
}
