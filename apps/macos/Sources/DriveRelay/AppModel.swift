import Foundation
import SwiftUI
import AppKit
import ServiceManagement
import Combine

enum Tab: String { case drives, replicate, activity, settings }

@MainActor
final class AppModel: ObservableObject {
    @Published var serverText: String = UserDefaults.standard.string(forKey: "server") ?? ""
    @Published var username: String? = UserDefaults.standard.string(forKey: "username")
    @Published var userRole: String = UserDefaults.standard.string(forKey: "userRole") ?? "user"
    @Published var autoConnectDriveID: String = UserDefaults.standard.string(forKey: "autoConnectDriveID") ?? "" {
        didSet { UserDefaults.standard.set(autoConnectDriveID, forKey: "autoConnectDriveID") }
    }
    @Published var drives: [Drive] = []
    @Published var oidcProviders: [OIDCProviderInfo] = []
    @Published var serverReachable = true
    @Published var lastError: String?
    @Published var statusNotice: String?
    @Published var selectedTab: Tab = .drives
    @Published var launchAtLogin: Bool = SMAppService.mainApp.status == .enabled
    @Published var usbip: UsbipComponent.Status = UsbipComponent.status()

    // Physical USB replication state
    @Published var physicalVolumes: [ExternalVolume] = []
    @Published var mountedVirtual: ExternalVolume?
    @Published var replicationRunning = false
    @Published var replicationProgress: ReplicationProgress?
    @Published var replicationSummary: ReplicationSummary?
    @Published var replicationError: String?

    private final class CancelFlag: @unchecked Sendable {
        private let lock = NSLock()
        private var _cancelled = false
        var isCancelled: Bool {
            lock.lock(); defer { lock.unlock() }
            return _cancelled
        }
        func cancel() {
            lock.lock(); _cancelled = true; lock.unlock()
        }
    }
    private var replicationCancel: CancelFlag?
    private var didAutoConnect = false

    let connection = ConnectionManager()
    let updater = Updater()
    private var timer: Timer?
    private var bag = Set<AnyCancellable>()

    var serverURL: URL? { ServerAddress.normalize(serverText) }
    var token: String? { Keychain.get("token") }
    var isSignedIn: Bool { token != nil && serverURL != nil }
    var isAdmin: Bool { userRole == "admin" }

    var connectedDrive: Drive? {
        guard let name = connection.state.connectedDriveName else { return nil }
        return drives.first { $0.name == name }
    }

    init() {
        connection.onChange = { [weak self] in Task { await self?.refresh() } }
        updater.canInterruptNow = { [weak self] in !(self?.connection.state.isActive ?? true) }
        // Re-publish child changes so views observing only the model update too.
        connection.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() }.store(in: &bag)
        updater.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() }.store(in: &bag)
        timer = Timer.scheduledTimer(withTimeInterval: 10, repeats: true) { [weak self] _ in
            Task { @MainActor in await self?.refresh() }
        }
        if Bundle.main.bundleURL.pathExtension == "app" {
            updater.startScheduledChecks()
        }
        Task { await refresh() }
    }

    func fetchOIDCProviders(for server: String) async {
        guard let url = ServerAddress.normalize(server) else { oidcProviders = []; return }
        do {
            oidcProviders = try await API(base: url, token: nil).oidcProviders()
        } catch {
            oidcProviders = []
        }
    }

    func signIn(server: String, user: String, password: String) async {
        guard let url = ServerAddress.normalize(server) else { lastError = "Enter a valid server address, e.g. https://relay.example.com"; return }
        do {
            let r = try await API(base: url, token: nil).login(username: user, password: password)
            finishSignIn(url: url, token: r.token, username: r.user.username, role: r.user.role)
            await refresh()
        } catch {
            lastError = error.localizedDescription
        }
    }

    func signInWithOIDC(server: String, provider: OIDCProviderInfo) async {
        guard let url = ServerAddress.normalize(server) else { lastError = "Enter a valid server address first."; return }
        do {
            let res = try await OIDCAuth.signIn(server: url, providerID: provider.id)
            let me = try await API(base: url, token: res.token).me()
            finishSignIn(url: url, token: res.token, username: me.username, role: me.role)
            await refresh()
        } catch {
            lastError = error.localizedDescription
        }
    }

    private func finishSignIn(url: URL, token: String, username: String, role: String) {
        Keychain.set(token, account: "token")
        serverText = url.absoluteString
        self.username = username
        self.userRole = role
        UserDefaults.standard.set(serverText, forKey: "server")
        UserDefaults.standard.set(username, forKey: "username")
        UserDefaults.standard.set(role, forKey: "userRole")
        lastError = nil
    }

    func signOut() {
        if connection.state.isActive { lastError = "Disconnect the drive before signing out."; return }
        Keychain.delete("token")
        username = nil
        userRole = "user"
        drives = []
        UserDefaults.standard.removeObject(forKey: "username")
        UserDefaults.standard.removeObject(forKey: "userRole")
    }

    func refresh() async {
        usbip = UsbipComponent.status()
        guard let url = serverURL, let token else { return }
        do {
            let api = API(base: url, token: token)
            async let ds = api.drives()
            async let me = api.me()
            let (loadedDrives, loadedMe) = try await (ds, me)
            drives = loadedDrives.filter { $0.archivedAt == nil }
            username = loadedMe.username
            userRole = loadedMe.role
            UserDefaults.standard.set(loadedMe.role, forKey: "userRole")
            serverReachable = true
            if lastError?.hasPrefix("Cannot reach") == true { lastError = nil }

            if !didAutoConnect && !autoConnectDriveID.isEmpty && !connection.state.isActive && usbip.isUsable {
                didAutoConnect = true
                if let target = drives.first(where: { $0.id == autoConnectDriveID && $0.canConnect(clientID: ClientID.value) }) {
                    connect(target)
                }
            }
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

    func connect(_ d: Drive, readOnly: Bool = false) {
        guard let url = serverURL, let token else { return }
        connection.connect(drive: d, server: url, token: token, readOnly: readOnly)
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
        guard let url = serverURL, let token else { throw APIError(message: "Not signed in") }
        try await API(base: url, token: token).createDrive(
            name: name,
            capacityBytes: capacityBytes,
            filesystem: filesystem,
            partitionScheme: partitionScheme,
            label: label,
            profile: profile,
            writeThrough: writeThrough
        )
        await refresh()
    }

    func triggerSync(_ d: Drive) async {
        guard let url = serverURL, let token else { return }
        do {
            try await API(base: url, token: token).triggerSync(driveID: d.id)
            statusNotice = "Cloud sync queued for \(d.name)."
            await refresh()
        } catch {
            lastError = error.localizedDescription
        }
    }

    func exportDiagnostics() async {
        guard let url = serverURL, let token else { return }
        do {
            let data = try await API(base: url, token: token).downloadDiagnostics()
            let panel = NSSavePanel()
            panel.nameFieldStringValue = "driverelay-diagnostics.tar.gz"
            if panel.runModal() == .OK, let dst = panel.url {
                try data.write(to: dst)
                statusNotice = "Diagnostics saved to \(dst.lastPathComponent)."
            }
        } catch {
            lastError = error.localizedDescription
        }
    }

    // MARK: Physical USB replication

    func refreshVolumes() {
        let virtualSerials = Set(drives.map { $0.usbSerial })
        let connectedSerial = connection.state.connectedSerial
        Task {
            let (phys, virt) = await Task.detached { () -> ([ExternalVolume], ExternalVolume?) in
                let p = Replicator.discoverPhysicalUSBVolumes(virtualSerials: virtualSerials)
                let v = connectedSerial.flatMap { Replicator.mountedVirtualVolume(serial: $0) }
                return (p, v)
            }.value
            self.physicalVolumes = phys
            self.mountedVirtual = virt
        }
    }

    func startReplication(source: URL, destination: URL, deleteExtra: Bool, verifyChecksums: Bool) {
        guard !replicationRunning else { return }
        replicationRunning = true
        replicationProgress = nil
        replicationSummary = nil
        replicationError = nil
        let flag = CancelFlag()
        replicationCancel = flag

        Task {
            do {
                let summary = try await Task.detached(priority: .userInitiated) { [weak self] in
                    try Replicator.sync(
                        source: source,
                        destination: destination,
                        deleteExtra: deleteExtra,
                        verifyChecksums: verifyChecksums,
                        isCancelled: { flag.isCancelled },
                        onProgress: { prog in
                            Task { @MainActor in
                                self?.replicationProgress = prog
                            }
                        }
                    )
                }.value
                self.replicationSummary = summary
                self.connection.log("Replication finished: \(summary.filesCopied) copied, \(summary.filesSkipped) unchanged, \(summary.filesDeleted) removed (\(formatBytes(summary.bytesCopied))).")
            } catch {
                self.replicationError = error.localizedDescription
                self.connection.log("Replication failed: \(error.localizedDescription)", error: true)
            }
            self.replicationRunning = false
            self.replicationCancel = nil
            self.refreshVolumes()
        }
    }

    func cancelReplication() {
        replicationCancel?.cancel()
    }

    func ejectPhysicalVolume(_ vol: ExternalVolume) {
        Task {
            let res = await Task.detached { Ejector.ejectBSDDisk(vol.bsdWholeDisk) }.value
            switch res {
            case .ejected:
                self.statusNotice = "Safely ejected \(vol.name)."
                self.refreshVolumes()
            case .busy(let m):
                self.replicationError = "Can't eject \(vol.name): \(m)"
            case .failed(let m):
                self.replicationError = "Eject failed for \(vol.name): \(m)"
            case .noDisk:
                self.refreshVolumes()
            }
        }
    }

    func setLaunchAtLogin(_ on: Bool) {
        do {
            if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
        } catch {
            lastError = "Launch at login: \(error.localizedDescription)"
        }
        launchAtLogin = SMAppService.mainApp.status == .enabled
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
