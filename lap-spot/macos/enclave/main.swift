// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

// triage-spot-enclave keeps the computer's signing key in the Mac's Secure
// Enclave for the spot (fleet/hwkey). The enclave makes the key and hands
// back a sealed form that only this Mac's enclave opens; the private part is
// never outside it.
//
//   triage-spot-enclave create           -> line 1: sealed key, base64; line 2: public key (X9.63), base64
//   triage-spot-enclave sign <file> <hex> -> the ECDSA signature of the 32-byte digest, DER, base64
//
// Exit 3 means this Mac has no Secure Enclave.
import CryptoKit
import Foundation

func fail(_ code: Int32, _ message: String) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(code)
}

struct Prehashed: Digest {
    static var byteCount: Int { 32 }
    let bytes: [UInt8]
    func withUnsafeBytes<R>(_ body: (UnsafeRawBufferPointer) throws -> R) rethrows -> R { try bytes.withUnsafeBytes(body) }
    static func == (a: Prehashed, b: Prehashed) -> Bool { a.bytes == b.bytes }
    func hash(into hasher: inout Hasher) { hasher.combine(bytes) }
    func makeIterator() -> Array<UInt8>.Iterator { bytes.makeIterator() }
    var description: String { "digest" }
}

let args = CommandLine.arguments
guard args.count >= 2 else { fail(2, "usage: triage-spot-enclave create | sign <sealed key file> <digest hex>") }
guard SecureEnclave.isAvailable else { fail(3, "this Mac has no Secure Enclave") }

do {
    switch args[1] {
    case "create":
        let key = try SecureEnclave.P256.Signing.PrivateKey()
        print(key.dataRepresentation.base64EncodedString())
        print(key.publicKey.x963Representation.base64EncodedString())
    case "sign":
        guard args.count == 4 else { fail(2, "sign needs the sealed key file and the digest") }
        let text = try String(contentsOfFile: args[2], encoding: .utf8)
        guard let line = text.split(separator: "\n").first, let sealed = Data(base64Encoded: String(line)) else { fail(2, "the sealed key does not read") }
        var digest = [UInt8]()
        var hex = Substring(args[3])
        while hex.count >= 2, let b = UInt8(hex.prefix(2), radix: 16) { digest.append(b); hex = hex.dropFirst(2) }
        guard digest.count == 32, hex.isEmpty else { fail(2, "the digest is 32 bytes in hex") }
        let key = try SecureEnclave.P256.Signing.PrivateKey(dataRepresentation: sealed)
        let signature = try key.signature(for: Prehashed(bytes: digest))
        print(signature.derRepresentation.base64EncodedString())
    default:
        fail(2, "unknown command " + args[1])
    }
} catch {
    fail(1, "the Secure Enclave refused: \(error)")
}
