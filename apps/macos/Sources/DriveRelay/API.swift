import Foundation

struct Lease: Codable, Equatable {
    var state: String
    var holderClient: String?
    var epoch: Int64?
}

struct LiveStats: Codable, Equatable {
    var attached: Bool?
    var session: String?
    var epoch: Int64?
    var readOnly: Bool?
    var readBytes: UInt64?
    var writeBytes: UInt64?
    var scsiCommands: UInt64?
    var scsiErrors: UInt64?
    var syncOps: UInt64?
}

struct SyncPolicySummary: Codable, Equatable {
    var providerId: String
    var mode: String
    var syncOnEject: Bool
    var enabled: Bool
}

struct SyncJobSummary: Codable, Equatable {
    var id: String
    var state: String
    var mode: String
    var trigger: String
    var bytesUploaded: Int64?
    var error: String?
    var finishedAt: Int64?
    var createdAt: Int64?
}

struct OIDCProviderInfo: Codable, Identifiable, Equatable {
    var id: String
    var name: String
}

struct Drive: Codable, Identifiable, Equatable {
    var id: String
    var name: String
    var capacityBytes: Int64
    var usedBytes: Int64?
    var filesystem: String
    var partitionScheme: String?
    var profile: String?
    var writeThrough: Bool?
    var usbSerial: String
    var access: String
    var needsCheck: Bool
    var archivedAt: Int64?
    var lease: Lease
    var live: LiveStats?
    var syncPolicy: SyncPolicySummary?
    var lastSync: SyncJobSummary?

    var schemeLabel: String { (partitionScheme ?? "mbr").uppercased() }
    var isFenced: Bool { lease.state == "fenced" }
    var isLeased: Bool { lease.state == "active" }

    func canConnect(clientID: String, readOnly: Bool = false) -> Bool {
        guard archivedAt == nil else { return false }
        if readOnly {
            guard access == "read" || access == "write" else { return false }
        } else {
            guard access == "write" else { return false }
        }
        if lease.state == "free" { return true }
        return lease.state == "active" && lease.holderClient == clientID
    }
    var canConnect: Bool { canConnect(clientID: "", readOnly: false) }
    var canConnectReadOnly: Bool { canConnect(clientID: "", readOnly: true) }
}

struct ServerEvent: Codable, Identifiable {
    var id: Int64
    var ts: Int64
    var type: String
    var driveId: String?
}

struct APIError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

struct LoginResult: Decodable {
    struct U: Decodable { var username: String; var role: String }
    var token: String
    var user: U
}

/// Thin async client for the DriveRelay control-plane API.
struct API {
    let base: URL
    var token: String?

    private static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.keyDecodingStrategy = .convertFromSnakeCase
        return d
    }()

    private func request(_ method: String, _ path: String, jsonBody: [String: Any]? = nil, timeout: TimeInterval = 15) async throws -> Data {
        guard let url = URL(string: path, relativeTo: base) else { throw APIError(message: "Invalid server address") }
        var req = URLRequest(url: url, timeoutInterval: timeout)
        req.httpMethod = method
        if let token { req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization") }
        if let jsonBody {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: jsonBody)
        }
        let data: Data
        let resp: URLResponse
        do {
            (data, resp) = try await URLSession.shared.data(for: req)
        } catch {
            throw APIError(message: "Cannot reach \(base.host ?? "the server"): \(error.localizedDescription)")
        }
        guard let http = resp as? HTTPURLResponse else { throw APIError(message: "Unexpected response") }
        if http.statusCode >= 400 {
            let msg = (try? JSONSerialization.jsonObject(with: data) as? [String: Any])?["error"] as? String
            throw APIError(message: msg ?? "Server returned HTTP \(http.statusCode)")
        }
        return data
    }

    func login(username: String, password: String) async throws -> LoginResult {
        let data = try await request("POST", "/api/v1/auth/login", jsonBody: ["username": username, "password": password])
        return try Self.decoder.decode(LoginResult.self, from: data)
    }

    func oidcProviders() async throws -> [OIDCProviderInfo] {
        try Self.decoder.decode([OIDCProviderInfo].self, from: try await request("GET", "/api/v1/auth/oidc/providers"))
    }

    func drives() async throws -> [Drive] {
        try Self.decoder.decode([Drive].self, from: try await request("GET", "/api/v1/drives"))
    }

    func me() async throws -> LoginResult.U {
        try Self.decoder.decode(LoginResult.U.self, from: try await request("GET", "/api/v1/me"))
    }

    func createDrive(
        name: String,
        capacityBytes: Int64,
        filesystem: String,
        partitionScheme: String,
        label: String,
        profile: String,
        writeThrough: Bool
    ) async throws {
        _ = try await request("POST", "/api/v1/drives", jsonBody: [
            "name": name,
            "capacity_bytes": capacityBytes,
            "filesystem": filesystem,
            "partition_scheme": partitionScheme,
            "label": label,
            "profile": profile,
            "write_through": writeThrough,
        ])
    }

    func triggerSync(driveID: String) async throws {
        _ = try await request("POST", "/api/v1/drives/\(driveID)/sync")
    }

    func downloadDiagnostics() async throws -> Data {
        try await request("GET", "/api/v1/system/diagnostics", timeout: 60)
    }
}

/// Pure helpers kept separate so they can be unit-tested without a server.
enum ServerAddress {
    /// Normalises user input ("relay.local:8080", "https://x/") to a base URL.
    static func normalize(_ input: String) -> URL? {
        var s = input.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !s.isEmpty else { return nil }
        if !s.contains("://") { s = "http://" + s }
        while s.hasSuffix("/") { s.removeLast() }
        guard let u = URL(string: s), let scheme = u.scheme, ["http", "https"].contains(scheme), u.host != nil else { return nil }
        return u
    }

    /// Plain HTTP is fine on a LAN but exposes the token (and the certificate pin) elsewhere.
    static func isInsecureRemote(_ url: URL) -> Bool {
        guard url.scheme == "http", let host = url.host?.lowercased() else { return false }
        if host == "localhost" || host.hasSuffix(".local") || host.hasSuffix(".lan") { return false }
        if host.hasPrefix("10.") || host.hasPrefix("192.168.") || host.hasPrefix("127.") { return false }
        if host.hasPrefix("172."), let second = Int(host.split(separator: ".").dropFirst().first ?? ""), (16...31).contains(second) { return false }
        if host.hasPrefix("100."), let second = Int(host.split(separator: ".").dropFirst().first ?? ""), (64...127).contains(second) { return false } // Tailscale CGNAT
        return true
    }
}

func formatBytes(_ n: Int64?) -> String {
    guard let n else { return "—" }
    return ByteCountFormatter.string(fromByteCount: n, countStyle: .binary)
}

func formatUIntBytes(_ n: UInt64?) -> String {
    guard let n else { return "—" }
    return ByteCountFormatter.string(fromByteCount: Int64(min(n, UInt64(Int64.max))), countStyle: .binary)
}
