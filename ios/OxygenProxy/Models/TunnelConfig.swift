import Foundation
import CryptoKit

/// A stored WireGuard configuration. `rawText` (the original wg-quick-style
/// text fetched from the API) is the source of truth — it's what will get
/// handed to the real tunnel once the Network Extension is back; the other
/// fields are cached for display so the UI doesn't need to re-parse on every
/// render.
///
/// This is a minimal line-based parser with no crypto dependency on
/// WireGuardKit (temporarily removed — see ios/README-BUILD.md). `identifier`
/// is a stable local hash of the private key, not the interface's real
/// public key; it's only used for the short display ID.
struct StoredTunnelConfig: Codable, Equatable {
    let rawText: String
    let interfaceAddress: String
    let identifier: String
    let dateAdded: Date

    /// First 8 characters of `identifier` — a short, stable pseudo-ID for
    /// display under the power toggle.
    var shortID: String {
        String(identifier.prefix(8))
    }

    /// Parses raw wg-quick config text (as returned by
    /// `GET /api/config`) into a `StoredTunnelConfig`, deriving the
    /// display fields from it.
    static func make(fromWgQuickConfig rawText: String) throws -> StoredTunnelConfig {
        var address = "—"
        var privateKey: String?

        for rawLine in rawText.split(whereSeparator: \.isNewline) {
            guard let equalsIndex = rawLine.firstIndex(of: "=") else { continue }
            let key = rawLine[..<equalsIndex].trimmingCharacters(in: .whitespaces).lowercased()
            let value = rawLine[rawLine.index(after: equalsIndex)...].trimmingCharacters(in: .whitespaces)
            switch key {
            case "address":
                address = value
            case "privatekey":
                privateKey = value
            default:
                break
            }
        }

        guard let privateKey, !privateKey.isEmpty else {
            throw ConfigParseError.missingPrivateKey
        }

        let digest = SHA256.hash(data: Data(privateKey.utf8))
        let identifier = Data(digest).base64EncodedString()

        return StoredTunnelConfig(
            rawText: rawText,
            interfaceAddress: address,
            identifier: identifier,
            dateAdded: Date()
        )
    }
}

enum ConfigParseError: LocalizedError {
    case missingPrivateKey

    var errorDescription: String? {
        "Конфигурация не содержит PrivateKey."
    }
}
