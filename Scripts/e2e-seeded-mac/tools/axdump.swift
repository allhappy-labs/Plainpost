import ApplicationServices
import Foundation
let pid = pid_t(CommandLine.arguments[1])!
let maxDepth = CommandLine.arguments.count > 2 ? Int(CommandLine.arguments[2])! : 12
print("trusted", AXIsProcessTrusted())
let app = AXUIElementCreateApplication(pid)
func attr(_ e: AXUIElement, _ a: String) -> AnyObject? { var v: AnyObject?; AXUIElementCopyAttributeValue(e, a as CFString, &v); return v }
func dump(_ e: AXUIElement, _ d: Int) {
  let role = attr(e, kAXRoleAttribute) as? String ?? "?"
  let title = (attr(e, kAXTitleAttribute) as? String) ?? ""
  let desc = (attr(e, kAXDescriptionAttribute) as? String) ?? ""
  let ident = (attr(e, kAXIdentifierAttribute) as? String) ?? ""
  var val = ""
  if let v = attr(e, kAXValueAttribute) { val = String(describing: v).prefix(60).description }
  let kids = attr(e, kAXChildrenAttribute) as? [AXUIElement] ?? []
  print(String(repeating: "  ", count: d) + "\(role) t=\(title.prefix(50)) d=\(desc.prefix(50)) id=\(ident) v=\(val) n=\(kids.count)")
  if d < maxDepth { for k in kids.prefix(40) { dump(k, d+1) } }
}
dump(app, 0)
