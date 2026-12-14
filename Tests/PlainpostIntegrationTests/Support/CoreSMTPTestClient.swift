import Foundation
import PlainpostCore
import PlainpostCoreBridge

/// The SMTP client a test sends with to a plaintext `LocalSMTPServer`: the app's one client
/// (`CoreSMTPClient`), through the process's real core (`PlainpostCoreRuntime.startForTesting()`
/// installs it). A loopback host is `onThisMac` plaintext, as Proton Mail Bridge is.
func loopbackSMTPClient(port: Int) -> CoreSMTPClient {
    PlainpostCoreRuntime.startForTesting()
    return CoreSMTPClient(host: "127.0.0.1", port: port, transport: ProviderTransportRuntime.installed)
}

/// The SMTP client for a `LocalImplicitTLSProxy` in front of a `LocalSMTPServer`: implicit TLS
/// through the real core, trusting only the proxy's certificate authority (`anchor`).
func implicitTLSSMTPClient(port: Int, anchor: Data) -> CoreSMTPClient {
    PlainpostCoreRuntime.startForTesting()
    return CoreSMTPClient(
        host: "127.0.0.1", port: port, transport: ProviderTransportRuntime.installed,
        security: .implicitTLS, trustAnchorsDER: [anchor]
    )
}
