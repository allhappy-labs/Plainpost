import ApplicationServices
import Foundation
let pid = pid_t(CommandLine.arguments[1])!
let value = Double(CommandLine.arguments[2])!
// axscroll <pid> <0…1> [identifier]: the list's scroll bar (default the mail list, `mailbox.list`).
let listID = CommandLine.arguments.count > 3 ? CommandLine.arguments[3] : "mailbox.list"
let app = AXUIElementCreateApplication(pid)
func attr(_ e: AXUIElement, _ a: String) -> AnyObject? { var v: AnyObject?; AXUIElementCopyAttributeValue(e, a as CFString, &v); return v }
func kids(_ e: AXUIElement) -> [AXUIElement] { attr(e, kAXChildrenAttribute) as? [AXUIElement] ?? [] }
func find(_ e: AXUIElement, _ d: Int, _ f: (AXUIElement) -> Bool) -> AXUIElement? {
  if f(e) { return e }; if d > 24 { return nil }
  for k in kids(e) { if let r = find(k, d+1, f) { return r } }; return nil }
let table = find(app, 0) { (attr($0, kAXIdentifierAttribute) as? String) == listID }!
var parent: AnyObject?; AXUIElementCopyAttributeValue(table, kAXParentAttribute as CFString, &parent)
let sa = parent as! AXUIElement
let bar = kids(sa).first { (attr($0, kAXRoleAttribute) as? String) == "AXScrollBar" }!
var settable: DarwinBoolean = false
AXUIElementIsAttributeSettable(bar, kAXValueAttribute as CFString, &settable)
let r = AXUIElementSetAttributeValue(bar, kAXValueAttribute as CFString, NSNumber(value: value))
let vis = (attr(table, "AXVisibleRows") as? [AXUIElement]) ?? []; let rows = vis.compactMap { row in find(row, 0) { (attr($0, kAXIdentifierAttribute) as? String) == "MacMailListCell" && (attr($0, kAXRoleAttribute) as? String) == "AXButton" } }
print("settable=\(settable) r=\(r.rawValue) rows=\(kids(table).count) first=\(rows.first.flatMap { attr($0, kAXDescriptionAttribute) as? String } ?? "-")")
