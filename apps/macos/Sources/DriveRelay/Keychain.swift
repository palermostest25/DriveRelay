import Foundation
import Security

/// Credentials live in the macOS Keychain, never in files or UserDefaults.
enum Keychain {
    private static let service = "app.driverelay.client"

    static func set(_ value: String, account: String) {
        let base: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(base as CFDictionary)
        var add = base
        add[kSecValueData as String] = Data(value.utf8)
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        SecItemAdd(add as CFDictionary, nil)
    }

    static func get(_ account: String) -> String? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var out: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &out) == errSecSuccess, let data = out as? Data else { return nil }
        return String(data: data, encoding: .utf8)
    }

    static func delete(_ account: String) {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
    }
}

/// A stable identifier for this Mac, used as the lease holder's client id.
enum ClientID {
    static var value: String {
        if let v = UserDefaults.standard.string(forKey: "clientID") { return v }
        let host = Host.current().localizedName ?? "mac"
        let v = "\(host)-\(UUID().uuidString.prefix(8).lowercased())"
        UserDefaults.standard.set(v, forKey: "clientID")
        return v
    }

    /// How this Mac is shown to others ("in use by alice on Studio Mac").
    static var displayName: String {
        let n = Host.current().localizedName ?? ProcessInfo.processInfo.hostName
        return n.hasSuffix(".local") ? String(n.dropLast(6)) : n
    }
}
