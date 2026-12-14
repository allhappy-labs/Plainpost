import Foundation
import PlainpostServiceIPC

// An MCP client's key and the CLI's store of them: the shared outside-client keys (`AgentClientKeys`,
// PlainpostServiceIPC), of kind `mcp`, in `MCPClients/` beside the database. The browser extension's native host keeps
// its own under the `browser` kind (agent-actions design, section 16).
typealias MCPClientKey = AgentClientKey
typealias MCPClientKeyStore = AgentClientKeyStore
typealias MCPClientKeyRecord = AgentClientKeyRecord
typealias MCPClientKeyStoreError = AgentClientKeyStoreError
typealias InMemoryMCPClientKeyStore = InMemoryAgentClientKeyStore
typealias SecureEnclaveMCPClientKeyStore = SecureEnclaveAgentClientKeyStore

extension SecureEnclaveAgentClientKeyStore {
    /// The CLI's MCP clients' keys in `directory`.
    init(directory: URL) {
        self.init(directory: directory, kind: .mcp)
    }
}
