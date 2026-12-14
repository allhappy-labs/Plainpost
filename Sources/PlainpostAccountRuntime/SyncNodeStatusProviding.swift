import Foundation
import PlainpostCore

/// Read-only, source-neutral Node diagnostics.  Keeping this capability
/// separate from provider onboarding lets cached authorities retain the
/// settings panel without exposing any provider mutation surface.
public protocol SyncNodeStatusProviding: Sendable {
    func status() async throws -> SyncNodeStatus
}
