import PlainpostCore
import SwiftUI

extension ThreadDetailModel {
    /// The sign-in code in the newest message; older messages' codes have
    /// usually expired.
    var verificationCode: String? {
        guard let newest = messages.last else { return nil }
        return VerificationCodeDetector.code(subject: subject, body: newest.safeBodyText)
    }
}

/// Shows the newest message's sign-in code above the conversation with a
/// one-tap Copy, so the code never has to be read out of the mail.
struct VerificationCodeBanner: View {
    let code: String
    @State private var copied = false

    var body: some View {
        // The code doesn't fit a notice's message line: it sits, large and selectable, on
        // the actions row with its Copy; where both don't fit whole on one line (large text,
        // a long code), Copy goes under the code rather than the code breaking beside it.
        PlainpostNotice(.info, message: "Verification code", systemImage: "key.fill", actionsPlacement: .below) {
            ValueActionRow(spacing: PlainpostTokens.Spacing.s, stackedSpacing: PlainpostTokens.Spacing.s) {
                Text(Self.grouped(code))
                    .font(PlainpostTokens.Typography.sheetTitle.monospaced())
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .textSelection(.enabled)
            } action: {
                Button {
                    MailClipboard.copy(code)
                    copied = true
                } label: {
                    Label(copied ? "Copied" : "Copy", systemImage: copied ? "checkmark" : "doc.on.doc")
                }
                .buttonStyle(.plainpost(.primary, size: .small))
                .accessibilityIdentifier("conversation.verificationCode.copy")
                .accessibilityHint("Copies the code to the clipboard.")
            }
        }
        .accessibilityLabel("Verification code \(code)")
        .accessibilityIdentifier("conversation.verificationCode")
        .task(id: copied) {
            guard copied else { return }
            try? await Task.sleep(for: .seconds(2))
            copied = false
        }
    }

    /// "482913" reads as "482 913"; the copied value keeps no space.
    static func grouped(_ code: String) -> String {
        guard code.allSatisfy(\.isNumber), code.count == 6 || code.count == 8 else { return code }
        let half = code.index(code.startIndex, offsetBy: code.count / 2)
        return code[..<half] + " " + code[half...]
    }
}
