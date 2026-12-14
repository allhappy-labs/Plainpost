/// Why Microsoft sign-in or setup failed in the Mac service, kept across XPC so the app shows the
/// same words as the iPhone, which runs setup in-process. The raw value crosses XPC in
/// `operationFailed`'s detail, after `MailActionRefusal` (1–18) and `AIProviderFailure` (101–).
/// `PlainpostAccounts` maps it to and from the errors setup throws.
public enum MicrosoftSetupFailure: Int, Sendable, CaseIterable {
    case notConfigured = 201
    case identityMismatch = 202
    case scopeMissing = 203
    case wrongAudience = 204
    case invalidGrant = 205
    case imapRefused = 206
    case sendingRefused = 207
}
