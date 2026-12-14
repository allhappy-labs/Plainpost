import Foundation
import PlainpostCalendarPresentation
import PlainpostCoreBridge
import PlainpostProtocolTypes
import XCTest

/// A reader core on an empty directory and the calendar's rules over it (P7-t1): what the apps' views ask.
class CalendarCoreTestCase: XCTestCase {
    private(set) var core: PlainpostCore!
    private(set) var rules: CoreCalendarRules!
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("calendar-rules-\(UUID().uuidString)")
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader))
        self.core = core
        rules = CoreCalendarRules(callRaw: { try core.callRaw($0) })
    }

    override func tearDown() {
        core?.close()
        core = nil
        rules = nil
        if let directory { try? FileManager.default.removeItem(at: directory) }
    }
}
