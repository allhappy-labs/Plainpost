// The Mac mailbox's list, open and scroll latency, read through Accessibility from outside the app
// (Scripts/measure-inbox-interactions.sh). Prints key=value lines.
//
//   measure-inbox-interactions <pid> <process-start-epoch> [opens] [scroll-steps]
//
// - list_seconds: from the process start until the mail list (`mailbox.list`) shows a row.
// - open_seconds_N: AXPress on the Nth list row until the reader's subject
//   (`mailbox.reader.subject`) shows; back_seconds_N: Back (`mailbox.reader.back-to-list`) until
//   the list shows a row again. Rows 0, 1, 2, … from the top, so each opens a conversation.
// - scroll_step_ms_*: the list's scroll bar set to the next position (0 → 1 in `scroll-steps`, then
//   back), each step timed until the app answered which rows are visible: the main thread's
//   scroll, layout and row work for that step. median, p95 and max over every step.
import ApplicationServices
import Foundation

guard CommandLine.arguments.count >= 3,
      let pid = Int32(CommandLine.arguments[1]),
      let processEpoch = TimeInterval(CommandLine.arguments[2]) else {
    FileHandle.standardError.write(Data("usage: measure-inbox-interactions <pid> <process-start-epoch> [opens] [scroll-steps]\n".utf8))
    exit(2)
}
let opens = CommandLine.arguments.count > 3 ? Int(CommandLine.arguments[3]) ?? 5 : 5
let scrollSteps = CommandLine.arguments.count > 4 ? Int(CommandLine.arguments[4]) ?? 20 : 20
guard AXIsProcessTrusted() else {
    FileHandle.standardError.write(Data("This process has no Accessibility permission.\n".utf8))
    exit(3)
}

let app = AXUIElementCreateApplication(pid)
AXUIElementSetMessagingTimeout(app, 10)

func attribute(_ element: AXUIElement, _ name: String) -> AnyObject? {
    var value: AnyObject?
    return AXUIElementCopyAttributeValue(element, name as CFString, &value) == .success ? value : nil
}
func children(_ element: AXUIElement) -> [AXUIElement] { attribute(element, kAXChildrenAttribute) as? [AXUIElement] ?? [] }
func identifier(_ element: AXUIElement) -> String? { attribute(element, kAXIdentifierAttribute) as? String }
func first(in element: AXUIElement, depth: Int = 0, maxDepth: Int, where match: (AXUIElement) -> Bool) -> AXUIElement? {
    if match(element) { return element }
    guard depth < maxDepth else { return nil }
    for child in children(element) {
        if let found = first(in: child, depth: depth + 1, maxDepth: maxDepth, where: match) { return found }
    }
    return nil
}
func now() -> TimeInterval { Date().timeIntervalSince1970 }
func wait(timeout: TimeInterval, _ condition: () -> Bool) -> Bool {
    let deadline = now() + timeout
    repeat {
        if condition() { return true }
        usleep(2_000)
    } while now() < deadline
    return false
}

func mainWindow() -> AXUIElement? {
    (attribute(app, kAXWindowsAttribute) as? [AXUIElement])?.first { identifier($0)?.hasPrefix("main") == true }
        ?? (attribute(app, kAXWindowsAttribute) as? [AXUIElement])?.first
}
func listTable() -> AXUIElement? {
    guard let window = mainWindow() else { return nil }
    return first(in: window, maxDepth: 4) { identifier($0) == "mailbox.list" }
}
/// The list's visible conversation rows (date headers left out), top first.
func visibleRows(_ table: AXUIElement) -> [AXUIElement] {
    let rows = attribute(table, "AXVisibleRows") as? [AXUIElement] ?? children(table)
    return rows.compactMap { row in
        first(in: row, maxDepth: 3) { identifier($0) == "MacMailListCell" && (attribute($0, kAXRoleAttribute) as? String) == "AXButton" }
    }
}
func readerSubject() -> AXUIElement? {
    guard let window = mainWindow() else { return nil }
    return first(in: window, maxDepth: 3) { identifier($0) == "mailbox.reader.subject" }
}
func backButton() -> AXUIElement? {
    guard let window = mainWindow() else { return nil }
    return first(in: window, maxDepth: 3) { identifier($0) == "mailbox.reader.back-to-list" }
}
func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data("measure-inbox-interactions: \(message)\n".utf8))
    exit(4)
}
func format(_ seconds: TimeInterval) -> String { String(format: "%.3f", seconds) }

// List.
guard wait(timeout: 20, { listTable().map { !visibleRows($0).isEmpty } ?? false }) else { fail("the mail list never showed a row") }
print("list_seconds=\(format(now() - processEpoch))")
// Let launch work (first replay, avatars, counts) settle before timing interactions.
sleep(2)

// Open and back.
var openTimes: [TimeInterval] = []
var backTimes: [TimeInterval] = []
for index in 0..<opens {
    guard let table = listTable() else { fail("no mail list before open \(index)") }
    let rows = visibleRows(table)
    guard index < rows.count else { break }
    let start = now()
    AXUIElementPerformAction(rows[index], kAXPressAction as CFString)
    guard wait(timeout: 10, { readerSubject() != nil }) else { fail("open \(index): the reader never showed") }
    let opened = now() - start
    openTimes.append(opened)
    print("open_seconds_\(index)=\(format(opened))")
    usleep(500_000)
    guard let back = backButton() else { fail("open \(index): no Back button") }
    let backStart = now()
    AXUIElementPerformAction(back, kAXPressAction as CFString)
    guard wait(timeout: 10, { listTable().map { !visibleRows($0).isEmpty } ?? false }) else { fail("back \(index): the list never came back") }
    let backed = now() - backStart
    backTimes.append(backed)
    print("back_seconds_\(index)=\(format(backed))")
    usleep(500_000)
}
func median(_ values: [TimeInterval]) -> TimeInterval {
    let sorted = values.sorted()
    guard !sorted.isEmpty else { return .nan }
    return sorted.count % 2 == 1 ? sorted[sorted.count / 2] : (sorted[sorted.count / 2 - 1] + sorted[sorted.count / 2]) / 2
}
func percentile(_ values: [TimeInterval], _ p: Double) -> TimeInterval {
    let sorted = values.sorted()
    guard !sorted.isEmpty else { return .nan }
    return sorted[min(sorted.count - 1, Int((Double(sorted.count - 1) * p).rounded(.up)))]
}
print("open_seconds_median=\(format(median(openTimes)))")
print("back_seconds_median=\(format(median(backTimes)))")

// Scroll.
guard let table = listTable() else { fail("no mail list to scroll") }
var parent: AnyObject?
AXUIElementCopyAttributeValue(table, kAXParentAttribute as CFString, &parent)
guard let scrollArea = parent.map({ $0 as! AXUIElement }),
      let bar = children(scrollArea).first(where: { (attribute($0, kAXRoleAttribute) as? String) == "AXScrollBar" }) else {
    fail("the mail list has no scroll bar (too few rows to scroll?)")
}
var steps: [TimeInterval] = []
let positions = (1...scrollSteps).map { Double($0) / Double(scrollSteps) } + (0..<scrollSteps).reversed().map { Double($0) / Double(scrollSteps) }
var moved = 0
var lastTop = visibleRows(table).first.flatMap { attribute($0, kAXDescriptionAttribute) as? String }
for position in positions {
    let start = now()
    AXUIElementSetAttributeValue(bar, kAXValueAttribute as CFString, NSNumber(value: position))
    let top = visibleRows(table).first.flatMap { attribute($0, kAXDescriptionAttribute) as? String }
    steps.append(now() - start)
    if top != lastTop { moved += 1 }
    lastTop = top
    usleep(50_000)
}
print("scroll_steps=\(steps.count)")
print("scroll_steps_moved=\(moved)")
print("scroll_step_ms_median=\(String(format: "%.1f", median(steps) * 1000))")
print("scroll_step_ms_p95=\(String(format: "%.1f", percentile(steps, 0.95) * 1000))")
print("scroll_step_ms_max=\(String(format: "%.1f", (steps.max() ?? .nan) * 1000))")
