import Foundation
import XCTest

/// The iPhone says Done, Remind Me, Snippets and Plainpost Sync: none of the retired words in
/// what its views show. A source audit of the folders the iPhone reaches, outside Mac-only code.
final class IPhoneWordsAuditTests: XCTestCase {
    private static let folders = [
        "Mobile", "Settings", "Onboarding", "AccountSetup", "Splits", "AskMail", "SyncNode", "Signatures",
        "Snippets", "Rules", "Scheduling", "Calendar", "Compose", "Voice", "Session", "Shell",
    ]
    private static let files = [
        "Agent/MailAgentWriteTools.swift", "Agent/MailSourceRowState.swift", "PlainpostSettingsViews.swift",
        "PlainpostRootView.swift",
    ]
    /// Retired words, and the internal ones a person shouldn't meet: Node, runtime, mirror.
    private static let retired = try! NSRegularExpression(
        pattern: #""(?:[^"\\]|\\.)*\b(Archive|Archived|Archiving|Snooze|Snoozed|Snoozing|Template|Templates|Sync Node|Node|[Rr]untime|[Mm]irror)\b(?:[^"\\]|\\.)*""#
    )

    func testNoArchiveOrSnoozeWordsOnIOS() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI")
        var urls = Self.files.map { root.appendingPathComponent($0) }
        for folder in Self.folders {
            let enumerator = FileManager.default.enumerator(at: root.appendingPathComponent(folder), includingPropertiesForKeys: nil)
            while let url = enumerator?.nextObject() as? URL {
                if url.pathExtension == "swift" { urls.append(url) }
            }
        }
        XCTAssertGreaterThan(urls.count, 50, "the audit reads the iPhone's views")
        var hits: [String] = []
        for url in urls {
            for (number, line) in Self.iOSLines(try String(contentsOf: url, encoding: .utf8)) {
                let trimmed = line.trimmingCharacters(in: .whitespaces)
                // Comments, accessibility ids and folder paths aren't shown words.
                if trimmed.hasPrefix("//") || line.contains("accessibilityIdentifier") || line.contains("Plainpost/Snoozed") { continue }
                if Self.retired.firstMatch(in: line, range: NSRange(line.startIndex..., in: line)) != nil {
                    hits.append("\(url.lastPathComponent):\(number): \(trimmed)")
                }
            }
        }
        XCTAssertEqual(hits, [], hits.joined(separator: "\n"))
    }

    /// The lines an iOS build compiles: `#if os(macOS)` regions are left out.
    private static func iOSLines(_ source: String) -> [(Int, String)] {
        var stack: [Bool] = []
        var lines: [(Int, String)] = []
        for (index, line) in source.components(separatedBy: "\n").enumerated() {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.hasPrefix("#if") {
                stack.append(trimmed.contains("os(macOS)") && !trimmed.contains("!os(macOS)"))
            } else if trimmed.hasPrefix("#elseif") || trimmed.hasPrefix("#else") {
                if let last = stack.popLast() { stack.append(trimmed.hasPrefix("#elseif") ? trimmed.contains("os(macOS)") : !last) }
            } else if trimmed.hasPrefix("#endif") {
                _ = stack.popLast()
            } else if !stack.contains(true) {
                lines.append((index + 1, line))
            }
        }
        return lines
    }
}
