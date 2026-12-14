import Combine
import Foundation
import PlainpostCore
import SwiftUI
import UniformTypeIdentifiers

/// What Settings › Advanced › Mail Engine says about the Go mail core's crashes and recovered errors (FFI-3), on
/// both apps. The core keeps them on the device (`CoreDiagnosticFiles`); nothing leaves it unless the user shares
/// the export.
public struct MailEngineDiagnosticsPresentation: Equatable, Sendable {
    public enum Status: Equatable, Sendable {
        /// A crash of this build the user hasn't dismissed yet: "the mail engine crashed last time".
        case crashed(Date)
        /// The newest crash, already seen, or one an earlier build had (this build never crashed since).
        case lastCrash(Date)
        case noCrashes
    }

    public let status: Status
    /// The recovered errors the fault logs hold.
    public let recoveredErrors: Int
    /// Whether there is anything to share.
    public let canShare: Bool

    /// `runningBuild` is when the running build was made (`runningBuildDate`): a crash before it was an earlier
    /// build's, which this build's restart didn't follow, so it's listed but never called out as new. The reports
    /// stay for the export either way.
    public static func make(report: CoreDiagnosticFiles.Report, acknowledgedCrash: Date?, runningBuild: Date?) -> Self {
        let status: Status
        if let latest = report.latestCrash {
            let unseen = acknowledgedCrash.map { latest > $0 } ?? true
            let thisBuild = runningBuild.map { latest >= $0 } ?? true
            status = unseen && thisBuild ? .crashed(latest) : .lastCrash(latest)
        } else {
            status = .noCrashes
        }
        return Self(status: status, recoveredErrors: report.faultCount, canShare: !report.isEmpty)
    }

    /// When the running build was made: its executable's modification date. Linking and signing write it last, and
    /// an install keeps it or sets it to the install time, so it comes before this build's first run either way (the
    /// build number can't tell builds apart: development builds all say 1). Nil when it can't be read or is in the
    /// future, and then every crash counts as this build's.
    public static func runningBuildDate(
        executable: URL? = Bundle.main.executableURL, now: Date = Date(), fileManager: FileManager = .default
    ) -> Date? {
        guard let executable,
              let date = (try? fileManager.attributesOfItem(atPath: executable.path))?[.modificationDate] as? Date,
              date <= now else { return nil }
        return date
    }

    public static let header = "Mail engine"
    public static let shareTitle = "Share Diagnostics…"

    /// A crash of this build the user hasn't dismissed yet.
    public var isCrashed: Bool {
        if case .crashed = status { return true }
        return false
    }

    public static let footer = "These reports stay on this device unless you share them. They hold the mail engine’s error messages and stack traces, not your mail."

    public static func crashedMessage(_ date: Date) -> String {
        "The mail engine crashed on \(date.formatted(date: .abbreviated, time: .shortened)). Plainpost restarted it; sharing its report helps fix the cause."
    }
}

/// The shared presenter of the Mail Engine section: it reads the core directory off the main actor, and keeps the
/// newest crash the user dismissed (so the row stops calling it new). A crash from before this build never shows
/// as new: after an update or a reinstall over old data, the earlier build's report is history.
@MainActor
final class MailEngineDiagnosticsModel: ObservableObject {
    static let acknowledgedKey = "settings.advanced.mailEngine.acknowledgedCrash"

    @Published private(set) var report = CoreDiagnosticFiles.Report()
    @Published private(set) var acknowledgedCrash: Date?
    private let directory: URL
    private let defaults: UserDefaults
    private let runningBuild: Date?

    init(
        directory: URL, defaults: UserDefaults = .standard,
        runningBuild: Date? = MailEngineDiagnosticsPresentation.runningBuildDate()
    ) {
        self.directory = directory
        self.defaults = defaults
        self.runningBuild = runningBuild
        let stored = defaults.double(forKey: Self.acknowledgedKey)
        acknowledgedCrash = stored > 0 ? Date(timeIntervalSince1970: stored) : nil
    }

    var presentation: MailEngineDiagnosticsPresentation {
        .make(report: report, acknowledgedCrash: acknowledgedCrash, runningBuild: runningBuild)
    }

    func refresh() async {
        let directory = directory
        report = await Task.detached(priority: .utility) { CoreDiagnosticFiles.report(in: directory) }.value
    }

    func dismissCrash() {
        guard let latest = report.latestCrash else { return }
        acknowledgedCrash = latest
        defaults.set(latest.timeIntervalSince1970, forKey: Self.acknowledgedKey)
    }
}

/// The export, made only when the user shares it: a zip of every kept crash report and fault log.
struct MailEngineDiagnosticsExport: Transferable {
    let report: CoreDiagnosticFiles.Report

    static var transferRepresentation: some TransferRepresentation {
        FileRepresentation(exportedContentType: .zip) { export in
            SentTransferredFile(try CoreDiagnosticFiles.archive(export.report))
        }
    }
}

/// Settings › Advanced › Mail Engine, one view for the Mac and the iPhone.
struct MailEngineDiagnosticsSection: View {
    @StateObject private var model: MailEngineDiagnosticsModel

    init(directory: URL) {
        _model = StateObject(wrappedValue: MailEngineDiagnosticsModel(directory: directory))
    }

    var body: some View {
        let presentation = model.presentation
        FormSection(MailEngineDiagnosticsPresentation.header, footer: MailEngineDiagnosticsPresentation.footer) {
            switch presentation.status {
            case .crashed(let date):
                FormStatus(.attention, MailEngineDiagnosticsPresentation.crashedMessage(date))
                    .accessibilityIdentifier("settings.advanced.mailEngine.crashed")
            case .lastCrash(let date):
                FormValueRow("Last crash", value: date.formatted(date: .abbreviated, time: .shortened))
            case .noCrashes:
                FormValueRow("Crashes", value: "None")
            }
            if presentation.recoveredErrors > 0 {
                FormValueRow("Recovered errors", value: presentation.recoveredErrors.formatted())
            }
            if presentation.canShare || presentation.isCrashed {
                FormActionRow {
                    if presentation.isCrashed {
                        FormButton("Dismiss", identifier: "settings.advanced.mailEngine.dismiss") { model.dismissCrash() }
                    }
                } primary: {
                    if presentation.canShare {
                        FormShareButton(
                            MailEngineDiagnosticsPresentation.shareTitle, item: MailEngineDiagnosticsExport(report: model.report),
                            preview: SharePreview("Plainpost Mail Engine Diagnostics"),
                            identifier: "settings.advanced.mailEngine.share"
                        )
                    }
                }
            }
        }
        .task { await model.refresh() }
    }
}
