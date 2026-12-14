import Foundation

/// Feature names a hosted Plainpost Sync Node lists in `GET /v1/capabilities`.
public extension NodeSyncCapabilities {
    /// `POST /v1/mail/providers/gmail/password-import`: a Gmail account with a Google app password.
    static let gmailAppPassword = "gmail_app_password.v1"
    /// `/v1/mail/providers/microsoft/*`: an Outlook.com or Microsoft 365 account. Whether the
    /// Node has its own Microsoft client is the capabilities route's answer.
    static let microsoftOAuth = "microsoft_oauth.v1"
    /// `GET /v1/status` carries the hosted account's state.
    static let hosted = "hosted.v1"
    /// The Node can export the account's data.
    static let dataExport = "data_export.v1"
    /// The Node asks for a fresh authorization before it erases the account.
    static let eraseAuthorization = "erase_authorization.v1"
    /// The Node schedules the erase of a closed account.
    static let eraseSchedule = "erase_schedule.v1"
}
