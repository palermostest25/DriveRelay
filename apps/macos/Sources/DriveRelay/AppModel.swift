import Foundation
import SwiftUI
import ServiceManagement
import Combine

enum Tab: String { case drives, activity, settings }

@MainActor
final class AppModel: ObservableObject {
    @Published var serverText: String = UserDefaults.standard.string(forKey: "server") ?? ""
    @Published var username: String? = UserDefaults.standard.string(forKey: "username")
    @Published var drives: [Drive] = []
    @Published var serverReachable = true
    @Published var lastError: String?
    @Published var selectedTab: Tab = .drives
    @Published var updateMessage: String?
    @Published var launchAtLogin: Bool = SMAppService.mainApp.status == .enabled
    @Published var usbip: UsbipComponent.Status = UsbipComponent.status()

    let connection = ConnectionManager()
    private var timer: Timer?
    private var bag = Set<AnyCancellable>()

    var serverURL: URL? { ServerAddress.normalize(serverText) }
    var token: String? { Keychain.get("token") }
    var isSignedIn: Bool { token != nil && serverURL != nil }

    init() {
        connection.onChange = { [weak self] in Task { await self?.refresh() } }
        // Re-publish connection changes so views observing only the model update too.
        connection.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() }.store(in: &bag)
        timer = Timer.scheduledTimer(withTimeInterval: 10, repeats: true) { [weak self] _ in
            Task { @MainActor in await self?.refresh() }
        }
        Task { await refresh() }
    }

    func signIn(server: String, user: String, password: String) async {
        guard let url = ServerAddress.normalize(server) else { lastError = "Enter a valid server address, e.g. https://relay.example.com"; return }
        do {
            let r = try await API(base: url, token: nil).login(username: user, password: password)
            Keychain.set(r.token, account: "token")
            serverText = url.absoluteString
            username = r.user.username
            UserDefaults.standard.set(serverText, forKey: "server")
            UserDefaults.standard.set(r.user.username, forKey: "username")
            lastError = nil
            await refresh()
        } catch {
            lastError = error.localizedDescription
        }
    }

    func signOut() {
        if connection.state.isActive { lastError = "Disconnect the drive before signing out."; return }
        Keychain.delete("token")
        username = nil
        drives = []
        UserDefaults.standard.removeObject(forKey: "username")
    }

    func refresh() async {
        usbip = UsbipComponent.status()
        guard let url = serverURL, let token else { return }
        do {
            drives = try await API(base: url, token: token).drives().filter { $0.archivedAt == nil }
            serverReachable = true
            if lastError?.hasPrefix("Cannot reach") == true { lastError = nil }
        } catch {
            serverReachable = false
            if let e = error as? APIError, e.message.contains("invalid or expired token") {
                Keychain.delete("token"); username = nil
                lastError = "Your session expired. Please sign in again."
            } else {
                lastError = error.localizedDescription
            }
        }
    }

    func connect(_ d: Drive) {
        guard let url = serverURL, let token else { return }
        connection.connect(drive: d, server: url, token: token)
    }

    func setLaunchAtLogin(_ on: Bool) {
        do {
            if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
        } catch {
            lastError = "Launch at login: \(error.localizedDescription)"
        }
        launchAtLogin = SMAppService.mainApp.status == .enabled
    }

    /// Checks GitHub for a newer release (falling back to prereleases if no stable release exists yet).
    /// Updates are installed by downloading the new DMG; silent self-update needs a Sparkle signing key and notarisation.
    func checkForUpdates() async {
        struct Rel: Decodable { var tag_name: String; var html_url: String; var draft: Bool? }
        guard let latestURL = URL(string: "https://api.github.com/repos/palermostest25/DriveRelay/releases/latest"),
              let listURL = URL(string: "https://api.github.com/repos/palermostest25/DriveRelay/releases?per_page=10") else { return }
        do {
            var rel: Rel?
            let (data, resp) = try await URLSession.shared.data(from: latestURL)
            if (resp as? HTTPURLResponse)?.statusCode == 200 {
                rel = try JSONDecoder().decode(Rel.self, from: data)
            } else {
                let (listData, listResp) = try await URLSession.shared.data(from: listURL)
                if (listResp as? HTTPURLResponse)?.statusCode == 200 {
                    let all = try JSONDecoder().decode([Rel].self, from: listData)
                    rel = all.first { $0.draft != true }
                }
            }
            guard let rel else { updateMessage = "No releases published yet."; return }
            let current = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0"
            if Version.isNewer(rel.tag_name, than: current) {
                updateMessage = "Version \(rel.tag_name) is available."
                if let u = URL(string: rel.html_url) { NSWorkspace.shared.open(u) }
            } else {
                updateMessage = "You're up to date (\(current))."
            }
        } catch {
            updateMessage = "Couldn't check for updates: \(error.localizedDescription)"
        }
    }
}

enum Version {
    /// SemVer comparison including prerelease identifiers (e.g. 0.1.0 > 0.1.0-alpha.3 > 0.1.0-alpha.2).
    static func isNewer(_ a: String, than b: String) -> Bool {
        func parse(_ s: String) -> (core: [Int], pre: [String]) {
            let trimmed = String(s.drop(while: { $0 == "v" || $0 == "V" }))
            let parts = trimmed.split(separator: "-", maxSplits: 1, omittingEmptySubsequences: false)
            let core = parts[0].split(separator: ".").map { Int($0) ?? 0 }
            let pre = parts.count > 1 ? parts[1].split(separator: ".").map(String.init) : []
            return (core, pre)
        }
        let x = parse(a), y = parse(b)
        for i in 0..<max(x.core.count, y.core.count) {
            let l = i < x.core.count ? x.core[i] : 0, r = i < y.core.count ? y.core[i] : 0
            if l != r { return l > r }
        }
        if x.pre.isEmpty != y.pre.isEmpty {
            return x.pre.isEmpty // stable beats prerelease of the same core version
        }
        for i in 0..<max(x.pre.count, y.pre.count) {
            if i >= x.pre.count { return false }
            if i >= y.pre.count { return true }
            if x.pre[i] == y.pre[i] { continue }
            if let li = Int(x.pre[i]), let ri = Int(y.pre[i]) {
                return li > ri
            }
            return x.pre[i] > y.pre[i]
        }
        return false
    }
}
