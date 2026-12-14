import ApplicationServices
import Foundation
// axpress <pid> <identifier-or-description-substring> [index] [action]
let pid = pid_t(CommandLine.arguments[1])!
let needle = CommandLine.arguments[2]
var index = CommandLine.arguments.count > 3 ? Int(CommandLine.arguments[3])! : 0
let text = CommandLine.arguments[4]
let app = AXUIElementCreateApplication(pid)
func attr(_ e: AXUIElement, _ a: String) -> AnyObject? { var v: AnyObject?; AXUIElementCopyAttributeValue(e, a as CFString, &v); return v }
var found: [AXUIElement] = []
func walk(_ e: AXUIElement, _ d: Int) {
  let ident = (attr(e, kAXIdentifierAttribute) as? String) ?? ""
  let desc = (attr(e, kAXDescriptionAttribute) as? String) ?? ""
  let title = (attr(e, kAXTitleAttribute) as? String) ?? ""
  if needle.hasPrefix("=") ? desc == String(needle.dropFirst()) : (ident == needle || desc.contains(needle) || title == needle) { found.append(e) }
  if d < 40 { for k in (attr(e, kAXChildrenAttribute) as? [AXUIElement] ?? []) { walk(k, d+1) } }
}
walk(app, 0)
if index < 0 { index = found.count + index }
guard index >= 0, index < found.count else { print("not found (\(found.count))"); exit(1) }
AXUIElementSetAttributeValue(found[index], kAXFocusedAttribute as CFString, kCFBooleanTrue); let r = AXUIElementSetAttributeValue(found[index], kAXValueAttribute as CFString, text as CFString)
print("matches=\(found.count) result=\(r.rawValue)")
