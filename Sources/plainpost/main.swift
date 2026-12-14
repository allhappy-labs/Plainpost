import Darwin
import Foundation
import PlainpostCLI
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostProtocolTypes
import PlainpostServiceIPC

@main
struct PlainpostCLIExecutable {
    static func main() async {
        installCoreHooks()
        let cli = PlainpostCLI(
            serviceClient: PlainpostServiceClient(capability: .cli),
            stdout: {
                FileHandle.standardOutput.write(Data($0.utf8))
            },
            stderr: {
                FileHandle.standardError.write(Data($0.utf8))
            }
        )
        do {
            let status = try await cli.run(
                Array(CommandLine.arguments.dropFirst())
            )
            exit(Int32(status))
        } catch {
            FileHandle.standardError.write(
                Data("Plainpost CLI failed.\n".utf8)
            )
            exit(EXIT_FAILURE)
        }
    }

    /// On an installed store (its core file beside it, migrated by the service) the CLI writes the moved tables
    /// through the service's writer core over its core channel (P4-f2), and reads them through a reader core of
    /// its own (phase 5 plan, decision 5; P5-r0b). The CLI library doesn't link the core's bridge (A8): it calls
    /// this hook before it opens such a store.
    static func installCoreHooks() {
        PlainpostCLI.coreWriterInstaller = { coreDirectory in
            CoreServiceClient.installAppWriter(channel: PlainpostServiceClient(capability: .cli), coreDirectory: coreDirectory)
            CLIReaderCore.install(coreDirectory: coreDirectory)
        }
        PlainpostCLI.coreReaderInstaller = { coreDirectory in
            CLIReaderCore.install(coreDirectory: coreDirectory)
        }
    }
}

/// The CLI's reader cores, one per core directory it opened a store beside (in practice the installed app's),
/// kept for the process's life as the Mac app keeps its own. One that doesn't open (the service hasn't made the
/// file at this schema yet) installs nothing: a read of a moved table then throws `noCoreReader`.
enum CLIReaderCore {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var cores: [String: PlainpostCore] = [:]

    static func install(coreDirectory: URL) {
        let key = coreDirectory.standardizedFileURL.path
        lock.withLock {
            if cores[key] == nil {
                // Its own crash and fault files ("cli", FFI-3): the app reader's stay the app's.
                cores[key] = try? PlainpostCore(configuration: .init(dataDirectory: coreDirectory, role: .reader, crashFileTag: "cli"))
            }
            if let core = cores[key] { CoreMailStoreReader.install(on: core) }
        }
    }
}
