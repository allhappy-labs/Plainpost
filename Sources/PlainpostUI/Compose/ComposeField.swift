/// A compose field (iPhone sheet and Mac composer), in the order Return and Tab walk them.
enum ComposeField: Hashable {
    case to, cc, bcc, subject, body

    /// Where Return goes from this field: To, then Cc and Bcc when they're shown, then Subject,
    /// then the body.
    func next(showsCcBcc: Bool) -> ComposeField {
        switch self {
        case .to: showsCcBcc ? .cc : .subject
        case .cc: .bcc
        case .bcc: .subject
        case .subject, .body: .body
        }
    }

    /// The order Tab walks the fields on the Mac: To, Cc and Bcc when shown, Subject, the body.
    /// The chips, the From choice and the Cc/Bcc buttons are left out.
    static func tabOrder(showsCcBcc: Bool) -> [ComposeField] {
        var order: [ComposeField] = [.to]
        var field = ComposeField.to
        while field != .body {
            field = field.next(showsCcBcc: showsCcBcc)
            order.append(field)
        }
        return order
    }
}
