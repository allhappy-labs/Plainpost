// The Mac calendar's open, week switch and scroll latency on the seeded Debug app, read through
// Accessibility from outside the app (Scripts/measure-calendar.sh mac). Prints key=value lines.
//
//   measure-calendar <pid> <process-start-epoch> [week-steps] [scroll-steps]
//
// - open_seconds: from pressing the rail's Calendar (`shell.rail.calendar`) until the week shows
//   a seeded event (`calendar.event.*`): the first painted week.
// - week_switch_ms_*: Next (`calendar.next`) `week-steps` times, then Previous as many, each timed
//   until the range (the title's value, `calendar.title`) changed and an event or day column showed again.
// - month_walk_ms: the first four Next presses together (a month, week by week).
// - scroll_step_ms_*: the week grid's scroll bar moved 0 → 1 in `scroll-steps`, then back, each
//   step timed until the app answered which events are visible.
import ApplicationServices
import Foundation

guard CommandLine.arguments.count >= 3,
      let pid = Int32(CommandLine.arguments[1]),
      let processEpoch = TimeInterval(CommandLine.arguments[2]) else {
    FileHandle.standardError.write(Data("usage: measure-calendar <pid> <process-start-epoch> [week-steps] [scroll-steps]\n".utf8))
    exit(2)
}
let weekSteps = max(4, CommandLine.arguments.count > 3 ? Int(CommandLine.arguments[3]) ?? 8 : 8)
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
func role(_ element: AXUIElement) -> String? { attribute(element, kAXRoleAttribute) as? String }
func parent(_ element: AXUIElement) -> AXUIElement? {
    guard let value = attribute(element, kAXParentAttribute) else { return nil }
    return (value as! AXUIElement)
}
func first(in element: AXUIElement, depth: Int = 0, maxDepth: Int = 40, where match: (AXUIElement) -> Bool) -> AXUIElement? {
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
func window() -> AXUIElement? {
    let windows = attribute(app, kAXWindowsAttribute) as? [AXUIElement]
    return windows?.first { identifier($0)?.hasPrefix("main") == true } ?? windows?.first
}
func element(_ id: String) -> AXUIElement? { window().flatMap { w in first(in: w) { identifier($0) == id } } }
func shownEvent() -> AXUIElement? {
    window().flatMap { w in first(in: w) { identifier($0)?.hasPrefix("calendar.event.") == true } }
}
func weekShown() -> Bool { shownEvent() != nil || element("calendar.week.day.0") != nil }
func text(_ element: AXUIElement?) -> String? {
    guard let element else { return nil }
    for name in [kAXValueAttribute, kAXTitleAttribute, kAXDescriptionAttribute] {
        if let value = attribute(element, name) as? String, !value.isEmpty { return value }
    }
    return nil
}
func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data("measure-calendar: \(message)\n".utf8))
    exit(4)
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
func report(_ name: String, _ values: [TimeInterval]) {
    print("\(name)_median=\(String(format: "%.1f", median(values) * 1000))")
    print("\(name)_p95=\(String(format: "%.1f", percentile(values, 0.95) * 1000))")
    print("\(name)_max=\(String(format: "%.1f", (values.max() ?? .nan) * 1000))")
}

// The mailbox first; let launch work settle so the calendar is timed alone.
guard wait(timeout: 30, { element("shell.rail.calendar") != nil }) else { fail("no Calendar in the rail (not a seeded app?)") }
print("rail_seconds=\(String(format: "%.3f", now() - processEpoch))")
sleep(2)

// Open.
guard let rail = element("shell.rail.calendar") else { fail("the rail's Calendar went away") }
let openStart = now()
guard AXUIElementPerformAction(rail, kAXPressAction as CFString) == .success else { fail("the rail's Calendar is not pressable") }
guard wait(timeout: 20, { shownEvent() != nil }) else { fail("the calendar never showed a seeded event") }
print("open_seconds=\(String(format: "%.3f", now() - openStart))")
sleep(1)

// Week switch.
var switches: [TimeInterval] = []
for (index, id) in (Array(repeating: "calendar.next", count: weekSteps) + Array(repeating: "calendar.previous", count: weekSteps)).enumerated() {
    guard let button = element(id) else { fail("no \(id)") }
    let before = text(element("calendar.title"))
    let start = now()
    AXUIElementPerformAction(button, kAXPressAction as CFString)
    guard wait(timeout: 10, { text(element("calendar.title")) != before && weekShown() }) else { fail("week switch \(index) never finished") }
    switches.append(now() - start)
    usleep(200_000)
}
report("week_switch_ms", switches)
print("month_walk_ms=\(String(format: "%.1f", switches.prefix(4).reduce(0, +) * 1000))")

// Scroll the week grid.
// The innermost scroll area holding a seeded event (SwiftUI leaves some parents unset, so search down).
func eventScrollArea(_ element: AXUIElement, depth: Int = 0) -> AXUIElement? {
    guard depth < 40 else { return nil }
    for child in children(element) {
        if let inner = eventScrollArea(child, depth: depth + 1) { return inner }
    }
    guard role(element) == "AXScrollArea",
          first(in: element, where: { identifier($0)?.hasPrefix("calendar.event.") == true }) != nil else { return nil }
    return element
}
if let area = window().flatMap({ eventScrollArea($0) }), let bar = attribute(area, kAXVerticalScrollBarAttribute).map({ $0 as! AXUIElement })
    ?? children(area).first(where: { role($0) == "AXScrollBar" }) {
    var steps: [TimeInterval] = []
    let positions = (1...scrollSteps).map { Double($0) / Double(scrollSteps) } + (0..<scrollSteps).reversed().map { Double($0) / Double(scrollSteps) }
    for position in positions {
        let start = now()
        AXUIElementSetAttributeValue(bar, kAXValueAttribute as CFString, NSNumber(value: position))
        _ = attribute(area, "AXVisibleChildren") ?? children(area) as AnyObject
        steps.append(now() - start)
        usleep(50_000)
    }
    print("scroll_steps=\(steps.count)")
    report("scroll_step_ms", steps)
} else {
    print("scroll_steps=0")
}
