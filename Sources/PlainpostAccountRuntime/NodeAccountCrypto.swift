import CryptoKit
import Foundation
import PlainpostAccountProtocol

/// The keyed operations of a Node account's join code and the Node's
/// signatures, matching `trust.DeriveNodeJoinMACKey`, `trust.NodeJoinRequestMAC`
/// and `account.VerifyProtocolSignature`.
public enum NodeAccountCrypto {
    /// HKDF-SHA256 of the code's 32-byte secret with no salt and info
    /// "Plainpost.Join.MAC.v1": the MAC key the Node holds.
    public static func macKey(secret: Data) -> Data {
        let key = HKDF<SHA256>.deriveKey(inputKeyMaterial: SymmetricKey(data: secret), salt: Data(), info: Data("Plainpost.Join.MAC.v1".utf8), outputByteCount: 32)
        return key.withUnsafeBytes { Data($0) }
    }

    /// HMAC-SHA256(macKey, the request transcript): the proof the joining
    /// device holds the code.
    public static func requestMAC(macKey: Data, request: NodeJoinRequestV2) -> Data {
        Data(HMAC<SHA256>.authenticationCode(for: NodeAccountTranscript.joinRequest(request), using: SymmetricKey(data: macKey)))
    }

    public static func constantTimeEqual(_ left: Data, _ right: Data) -> Bool {
        guard left.count == right.count else { return false }
        return zip(left, right).reduce(UInt8(0)) { $0 | ($1.0 ^ $1.1) } == 0
    }

    /// A version 4 UUID string from 16 random bytes.
    public static func uuidV4(_ bytes: Data) throws -> String {
        guard bytes.count == 16 else { throw AccountRuntimeError.cryptographicFailure }
        var value = Array(bytes)
        value[6] = value[6] & 0x0f | 0x40
        value[8] = value[8] & 0x3f | 0x80
        let uuid = UUID(uuid: (value[0], value[1], value[2], value[3], value[4], value[5], value[6], value[7], value[8], value[9], value[10], value[11], value[12], value[13], value[14], value[15]))
        return uuid.uuidString.lowercased()
    }

    /// A low-S P-256 ECDSA signature over SHA-256 of `transcript`.
    public static func verify(publicKey: Data, transcript: Data, signature: Data) -> Bool {
        guard (try? AccountWireCodec.validateLowSSignature(signature)) != nil,
              let key = try? P256.Signing.PublicKey(x963Representation: publicKey),
              let value = try? P256.Signing.ECDSASignature(rawRepresentation: signature)
        else { return false }
        return key.isValidSignature(value, for: transcript)
    }

    /// Verifies a Node-signed document with the Node's signing key.
    public static func verify(_ document: NodeSignedDocumentV1, nodeSigningKey: Data, kind: String) -> Bool {
        document.kind == kind && verify(publicKey: nodeSigningKey, transcript: document.transcript, signature: document.signature)
    }

    public static func sha256(_ data: Data) -> Data { Data(SHA256.hash(data: data)) }
}
