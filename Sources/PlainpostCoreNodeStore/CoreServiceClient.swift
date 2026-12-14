import Foundation
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The service's writer core, from the Mac app (Spec A5, P4-f2): `PlainpostCoreClient` over the XPC core channel
/// (`performCoreRequest`). The bytes are the core's own (request and response envelopes); a core refusal comes
/// back as `PlainpostCore.CoreError.failed`, exactly as from an in-process core, so `CoreMailStoreWriter` maps it
/// to the same store error. The service admits only the app's writes (`PlainpostCoreRequestPolicy`).
public struct CoreServiceClient: PlainpostCoreClient {
    public let channel: any PlainpostCoreRequestChannel

    public init(channel: any PlainpostCoreRequestChannel) {
        self.channel = channel
    }

    public func coreCallRaw(_ envelope: Data) throws -> Data {
        try channel.performCoreRequestBlocking(envelope)
    }

    public func coreSubmit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        return try PlainpostCore.result(ofResponse: await channel.performCoreRequest(envelope, submit: true))
    }

    public func coreSubmitReportingProviderFailure(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        return try PlainpostCore.result(
            reportingProviderFailureInResponse: await channel.performCoreRequest(envelope, submit: true))
    }

    /// The Mac app's writes into the moved tables go to the service (P4-f2): installs a `CoreMailStoreWriter` over
    /// `channel` for `<coreDirectory>/core-mail.sqlite`, the file the app's stores attach, so every shared
    /// `SQLiteMailStore` write the app process makes (composer autosave and discard, labels, Smart Inbox's
    /// apply, Auto Done, rules, deny and approval, setup, sync preferences, deletion) runs in the service's core.
    ///
    /// It also installs the Node bulk-hiding writer over the same channel (`CoreNodeHostMailWriters`).
    public static func installAppWriter(channel: any PlainpostCoreRequestChannel, coreDirectory: URL) {
        let coreFile = CoreMailStoreWriter.coreFile(inDirectory: coreDirectory)
        CoreMailStoreWriter.install(client: CoreServiceClient(channel: channel), forCoreFile: coreFile)
        CoreNodeHostMailWriters.install({ nodeHostMailWriter(channel: channel, appStore: $0) }, forCoreFile: coreFile)
    }

    public static func uninstallAppWriter(coreDirectory: URL) {
        let coreFile = CoreMailStoreWriter.coreFile(inDirectory: coreDirectory)
        CoreMailStoreWriter.uninstall(forCoreFile: coreFile)
        CoreNodeHostMailWriters.uninstall(forCoreFile: coreFile)
    }

    /// Node bulk hiding from the app (`NodeBulkMailCoordinator`'s writer), over the same channel.
    public static func nodeHostMailWriter(channel: any PlainpostCoreRequestChannel, appStore: SQLiteMailStore) -> CoreNodeHostMailWriter {
        CoreNodeHostMailWriter(appStore: appStore) { try channel.performCoreRequestBlocking($0) }
    }
}
