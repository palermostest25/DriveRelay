import Foundation
import AppKit
import UserNotifications

enum ConnState: Equatable {
    case idle
    case connecting(String)
    case connected(drive: String, serial: String, port: Int, readOnly: Bool)
    case ejecting(String)
    case failed(String)

    var isActive: Bool {
        switch self {
        case .idle, .failed: return false
        default: return true
        }
    }

    var connectedSerial: String? {
        if case .connected(_, let serial, _, _) = self { return serial }
        return nil
    }

    var connectedDriveName: String? {
        if case .connected(let name, _, _, _) = self { return name }
        return nil
    }

    /// The drive this Mac is busy with, whatever the stage.
    var driveName: String? {
        switch self {
        case .connecting(let n), .ejecting(let n): return n
        case .connected(let n, _, _, _): return n
        default: return nil
        }
    }
}

struct ActivityLine: Identifiable {
    let id = UUID()
    let date = Date()
    let text: String
    let isError: Bool
}

/// Someone else asked for the drive this Mac has.
struct HandoverPrompt: Equatable {
    var id: String
    var who: String
    var force: Bool
    var deadline: Date
    /// Set when the volume could not be ejected because something has files open.
    var busyMessage: String?
}

/// A problem that needs the person's attention, with what to do about it.
struct DriveProblem: Equatable, Identifiable {
    let id = UUID()
    var driveID: String
    var driveName: String
    var title: String
    var message: String
    var offerErase = false
    var offerCheck = false
}

enum Notifier {
    static func post(_ title: String, _ body: String) {
        guard Bundle.main.bundleURL.pathExtension == "app" else { return }
        let c = UNMutableNotificationContent()
        c.title = title
        c.body = body
        c.sound = .default
        UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: UUID().uuidString, content: c, trigger: nil))
    }
}

/// Runs the embedded `driverelay-engine` (the Go client: pinned-TLS bridge that survives network
/// drops, lease heartbeat, release) and drives the unmodified upstream usbip client through it.
/// This type adds the macOS parts: safe eject, automatic check & repair, handing the drive to
/// another Mac, reconnecting by itself, and notifications that say what to do.
@MainActor
final class ConnectionManager: ObservableObject {
    @Published private(set) var state: ConnState = .idle
    @Published private(set) var activity: [ActivityLine] = []
    @Published var ejectMessage: String?
    /// Network trouble that is being handled automatically.
    @Published private(set) var networkBanner: String?
    @Published private(set) var handover: HandoverPrompt?
    @Published private(set) var repairStatus: String?
    @Published var problem: DriveProblem?

    /// Asked before an automatic reconnect: is the drive still ours to take back?
    var reconnectCheck: (@MainActor (String) async -> ReconnectDecision)?
    var onChange: (() -> Void)?

    enum ReconnectDecision { case retry, stop(String) }

    private struct Plan {
        var drive: Drive
        var server: URL
        var token: String
        var readOnly: Bool
    }

    private enum EndReason: Equatable {
        case network, usbip, leaseLost, emergency
        case takenOver(String)
        case attachFailed(String)
    }

    private var process: Process?
    private var stdoutBuffer = Data()
    private var lastError: String?
    private var releasedCleanly: Bool?
    private var currentDrive = ""
    private var currentDriveID = ""
    private var currentSerial = ""
    private var currentReadOnly = false
    private var sessionID = ""
    private var lastSessionID = ""

    private var plan: Plan?
    private var endReason: EndReason?
    private var stopRequested = false   // the person ejected, cut, or handed the drive over
    private var handingOver = false
    private var reconnectAttempt = 0
    private var reconnectSince: Date?
    private var reconnectTask: Task<Void, Never>?
    private var networkNotifyTask: Task<Void, Never>?
    private var notifiedNetwork = false
    private var handoverTimer: Task<Void, Never>?
    private var declinedRequests = Set<String>()
    private var repairing = false

    static let reconnectWindow: TimeInterval = 600

    var symbolName: String {
        if networkBanner != nil || handover != nil { return "externaldrive.badge.exclamationmark" }
        switch state {
        case .idle: return "externaldrive"
        case .connecting, .ejecting: return "externaldrive.badge.timemachine"
        case .connected: return "externaldrive.fill.badge.checkmark"
        case .failed: return "externaldrive.badge.exclamationmark"
        }
    }

    var isReconnecting: Bool { plan != nil && reconnectAttempt > 0 }
    var isRepairing: Bool { repairing }

    /// Location of the embedded engine. `DRIVERELAY_ENGINE` lets `swift run` use a locally built one.
    static var engineURL: URL? {
        if let p = ProcessInfo.processInfo.environment["DRIVERELAY_ENGINE"] { return URL(fileURLWithPath: p) }
        return Bundle.main.url(forAuxiliaryExecutable: "driverelay-engine")
    }

    private var api: API? {
        guard let plan else { return nil }
        return API(base: plan.server, token: plan.token)
    }

    // MARK: connect

    func connect(drive: Drive, server: URL, token: String, readOnly: Bool = false) {
        guard !state.isActive else { return }
        cancelReconnect(silently: true)
        plan = Plan(drive: drive, server: server, token: token, readOnly: readOnly)
        reconnectAttempt = 0
        reconnectSince = nil
        if problem?.driveID == drive.id { problem = nil }
        launch()
    }

    private func launch() {
        guard let plan else { return }
        let drive = plan.drive
        let componentStatus = UsbipComponent.status()
        guard componentStatus.isUsable else {
            self.plan = nil
            fail(componentStatus.description)
            return
        }
        guard let engine = Self.engineURL else {
            self.plan = nil
            fail("The embedded connection engine is missing from this app bundle.")
            return
        }
        currentDrive = drive.name
        currentDriveID = drive.id
        currentSerial = drive.usbSerial
        currentReadOnly = plan.readOnly
        sessionID = ""
        lastError = nil
        releasedCleanly = nil
        endReason = nil
        stopRequested = false
        handingOver = false
        ejectMessage = nil
        stdoutBuffer = Data()
        state = .connecting(drive.name)
        log(reconnectAttempt > 0 ? "Reconnecting to \(drive.name) (attempt \(reconnectAttempt))…"
            : "Connecting to \(drive.name)\(plan.readOnly ? " (read-only)" : "")…")

        let p = Process()
        p.executableURL = engine
        var args = ["connect", "-json"]
        if plan.readOnly { args.append("-readonly") }
        args.append(drive.id)
        p.arguments = args
        var env = ProcessInfo.processInfo.environment
        env["DRIVERELAY_SERVER"] = plan.server.absoluteString
        env["DRIVERELAY_TOKEN"] = plan.token
        env["DRIVERELAY_CLIENT_ID"] = ClientID.value
        env["DRIVERELAY_CLIENT_NAME"] = ClientID.displayName
        // An environment value preserves paths containing spaces without shell parsing.
        env["DRIVERELAY_USBIP_BINARY"] = UsbipComponent.binaryURL().path
        p.environment = env
        let out = Pipe(), err = Pipe()
        p.standardOutput = out
        p.standardError = err
        out.fileHandleForReading.readabilityHandler = { [weak self] h in
            let d = h.availableData
            if d.isEmpty { h.readabilityHandler = nil; return }
            Task { @MainActor in self?.ingest(d) }
        }
        err.fileHandleForReading.readabilityHandler = { [weak self] h in
            let d = h.availableData
            if d.isEmpty { h.readabilityHandler = nil; return }
            if let s = String(data: d, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines), !s.isEmpty {
                Task { @MainActor in self?.log(s, error: true) }
            }
        }
        p.terminationHandler = { [weak self] proc in
            let status = proc.terminationStatus
            Task { @MainActor in self?.terminated(status: status) }
        }
        do {
            try p.run()
            process = p
        } catch {
            self.plan = nil
            fail("Could not start the connection engine: \(error.localizedDescription)")
        }
    }

    private func ingest(_ data: Data) {
        stdoutBuffer.append(data)
        while let nl = stdoutBuffer.firstIndex(of: 0x0A) {
            let line = stdoutBuffer.subdata(in: stdoutBuffer.startIndex..<nl)
            stdoutBuffer.removeSubrange(stdoutBuffer.startIndex...nl)
            guard let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any],
                  let event = obj["event"] as? String else { continue }
            handle(event: event, obj)
        }
    }

    private func handle(event: String, _ o: [String: Any]) {
        switch event {
        case "attached":
            let port = (o["port"] as? Int) ?? 0
            let ro = (o["mode"] as? String) == "read" || currentReadOnly
            sessionID = o["session_id"] as? String ?? ""
            lastSessionID = sessionID
            let needsCheck = o["needs_check"] as? Bool == true
            let recovered = o["recovered"] as? Bool == true
            log("Connected (\(ro ? "read-only" : "read/write")). Attaching USB device…")
            state = .connected(drive: currentDrive, serial: currentSerial, port: port, readOnly: ro)
            if reconnectAttempt > 0 {
                Notifier.post("\(currentDrive) is back", "Reconnected to the server.")
            }
            reconnectAttempt = 0
            reconnectSince = nil
            networkBanner = nil
            if needsCheck {
                log(recovered ? "The last session on this drive was cut off; checking it." : "This drive is flagged for a check.", error: true)
                if ro {
                    problem = DriveProblem(driveID: currentDriveID, driveName: currentDrive,
                                           title: "\(currentDrive) needs a check",
                                           message: "It wasn't ejected cleanly last time. Connect it Read/Write once and DriveRelay will check and repair it automatically.")
                } else {
                    checkAndRepair(automatic: true)
                }
            }
        case "device_started":
            log("USB device attached. It should appear in Finder shortly.")
        case "reconnecting":
            // After an eject, hand-over or emergency cut the tunnel closing is expected.
            if stopRequested || handingOver { break }
            log("Network dropped; reconnecting. The drive stays mounted.", error: true)
            networkBanner = "Network dropped. Reconnecting… \(currentDrive) stays mounted and nothing is lost if it comes back within a minute."
            networkNotifyTask?.cancel()
            networkNotifyTask = Task { [weak self] in
                try? await Task.sleep(nanoseconds: 8_000_000_000)
                guard let self, !Task.isCancelled, self.networkBanner != nil else { return }
                self.notifiedNetwork = true
                Notifier.post("Reconnecting to \(self.currentDrive)…", "The network dropped. Keep rekordbox open; the drive stays mounted while DriveRelay reconnects.")
            }
        case "reconnected":
            log("Reconnected; nothing was lost.")
            networkNotifyTask?.cancel()
            networkBanner = nil
            if notifiedNetwork {
                Notifier.post("\(currentDrive) reconnected", "Nothing was lost.")
                notifiedNetwork = false
            }
        case "data_plane_lost":
            endReason = endReason ?? .network
            log("Couldn't reconnect in time: \(o["error"] as? String ?? "")", error: true)
        case "heartbeat_failed":
            let n = (o["count"] as? Int) ?? 0
            log("Server unreachable (\(n) missed heartbeat\(n == 1 ? "" : "s")).", error: true)
        case "heartbeat_recovered":
            log("Server reachable again.")
        case "tunnel_error":
            log("Tunnel: \(o["error"] as? String ?? "error")", error: true)
        case "lease_lost":
            if (o["reason"] as? String) == "taken_over" {
                let by = (o["by"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? "Another computer"
                endReason = .takenOver(by)
            } else {
                endReason = endReason ?? .leaseLost
            }
            log("The server ended this session: \(o["error"] as? String ?? "")", error: true)
        case "usbip_exited":
            if endReason == nil {
                endReason = (o["reason"] as? String) == "network" ? .network : .usbip
            }
            log("USB connection ended: \(o["error"] as? String ?? "")", error: true)
        case "emergency":
            endReason = .emergency
            log("Emergency disconnect: the drive will be checked and repaired next time it connects.", error: true)
        case "takeover_requested":
            handleHandoverRequest(o)
        case "takeover_cleared":
            if !handingOver, let h = handover {
                log("\(h.who) no longer needs \(currentDrive).")
                handover = nil
                handoverTimer?.cancel()
            }
        case "error":
            let msg = o["error"] as? String ?? "Unknown error"
            lastError = msg
            if (o["stage"] as? String) == "attach" || (o["stage"] as? String) == "find" {
                endReason = .attachFailed(msg)
            }
            log(msg, error: true)
        case "released":
            releasedCleanly = o["clean"] as? Bool
            log(releasedCleanly == true ? "Released. The server has flushed the drive."
                : "Released without a clean eject; the drive will be checked next time it connects.", error: releasedCleanly != true)
        default:
            break
        }
    }

    private func terminated(status: Int32) {
        process = nil
        networkNotifyTask?.cancel()
        handoverTimer?.cancel()
        networkBanner = nil
        let drive = currentDrive

        if handingOver {
            let who = handover?.who ?? "the other Mac"
            handover = nil
            handingOver = false
            plan = nil
            state = .idle
            Notifier.post("\(drive) handed over", "\(who) has it now.")
            log("Handed \(drive) over to \(who).")
        } else if stopRequested {
            plan = nil
            state = .idle
        } else if case .takenOver(let by)? = endReason {
            plan = nil
            handover = nil
            state = .idle
            Notifier.post("\(by) took over \(drive)", "Everything saved before the hand-over is on the drive. Connect again later if you need it back.")
            log("\(by) took over \(drive).", error: true)
        } else if releasedCleanly == true && status == 0 && endReason == nil {
            plan = nil
            state = .idle
        } else if case .attachFailed(let msg)? = endReason, reconnectAttempt == 0 {
            plan = nil
            state = .failed(friendly(msg))
        } else if plan != nil {
            scheduleReconnect()
        } else {
            state = .failed(lastError.map(friendly) ?? "The connection ended unexpectedly (exit \(status)).")
        }
        onChange?()
    }

    private func friendly(_ msg: String) -> String {
        if msg.contains("in use on another computer") || msg.contains("write-leased") {
            return "\(currentDrive) is in use on another computer. Use Take Over to ask for it."
        }
        return msg
    }

    // MARK: automatic reconnect

    private func scheduleReconnect() {
        guard let plan else { return }
        let since = reconnectSince ?? Date()
        reconnectSince = since
        if Date().timeIntervalSince(since) > Self.reconnectWindow {
            self.plan = nil
            reconnectAttempt = 0
            state = .failed("Couldn't reconnect to \(plan.drive.name) for 10 minutes. Check this Mac's network, then click Connect.")
            Notifier.post("Couldn't reconnect to \(plan.drive.name)", "Check the network, then click Connect. The drive will be checked and repaired when it connects.")
            return
        }
        if case .attachFailed(let msg)? = endReason, msg.contains("in use on another computer") || msg.contains("write-leased") {
            self.plan = nil
            reconnectAttempt = 0
            state = .idle
            Notifier.post("\(plan.drive.name) is in use elsewhere", "Another computer connected to it while this Mac was offline.")
            return
        }
        reconnectAttempt += 1
        if reconnectAttempt == 1 {
            Notifier.post("Lost the connection to \(plan.drive.name)", "Reconnecting automatically. If macOS says the disk wasn't ejected properly, that's expected; DriveRelay checks and repairs it when it's back.")
        }
        state = .connecting(plan.drive.name)
        networkBanner = "Lost the connection to \(plan.drive.name). Reconnecting automatically (attempt \(reconnectAttempt))…"
        let delay = min(pow(2.0, Double(min(reconnectAttempt, 5))), 30)
        let driveID = plan.drive.id
        reconnectTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            guard let self, !Task.isCancelled, self.plan != nil else { return }
            var decision = await self.ownSessionTakenOver()
            if decision == nil, let check = self.reconnectCheck { decision = await check(driveID) }
            if case .stop(let why)? = decision {
                guard !Task.isCancelled else { return }
                self.plan = nil
                self.reconnectAttempt = 0
                self.networkBanner = nil
                self.state = .idle
                Notifier.post("Not reconnecting to \(self.currentDrive)", why)
                self.log(why, error: true)
                return
            }
            guard !Task.isCancelled, self.plan != nil else { return }
            self.launch()
        }
    }

    /// If the server ended our last session because someone took the drive over, reconnecting
    /// would grab it back from them.
    private func ownSessionTakenOver() async -> ReconnectDecision? {
        guard !lastSessionID.isEmpty, let api else { return nil }
        guard let st = try? await api.sessionStatus(sessionID: lastSessionID), st.closedReason == "taken_over" else { return nil }
        let by = st.takenOverBy ?? "Someone"
        return .stop("\(by) took over \(currentDrive).")
    }

    /// "Stop reconnecting".
    func cancelReconnect(silently: Bool = false) {
        reconnectTask?.cancel()
        reconnectTask = nil
        guard reconnectAttempt > 0 else { return }
        reconnectAttempt = 0
        plan = nil
        networkBanner = nil
        if let p = process, p.isRunning {
            stopRequested = true
            p.interrupt()
        } else if !silently {
            state = .idle
        }
    }

    // MARK: check & repair

    /// Checks (and if needed repairs) the drive's volumes, tells the server, and notifies.
    func checkAndRepair(automatic: Bool = false) {
        guard case let .connected(drive, serial, _, ro) = state, !repairing else { return }
        guard !ro else {
            problem = DriveProblem(driveID: currentDriveID, driveName: drive, title: "Read-only connection",
                                   message: "Connect \(drive) Read/Write to check and repair it.")
            return
        }
        let driveID = currentDriveID
        let api = self.api
        repairing = true
        repairStatus = "Checking \(drive)…"
        log(automatic ? "Checking \(drive) because it wasn't ejected cleanly last time…" : "Checking \(drive)…")
        let progress: @Sendable (String) -> Void = { [weak self] line in
            Task { @MainActor in self?.log(line) }
        }
        Task { [weak self] in
            let outcome = await Task.detached(priority: .userInitiated) {
                Repairer.checkAndRepair(serial: serial, log: progress)
            }.value
            guard let self else { return }
            self.repairing = false
            self.repairStatus = nil
            let ok: Bool
            switch outcome.kind {
            case .healthy, .repaired, .nothingToCheck: ok = true
            default: ok = false
            }
            if outcome.kind != .notFound && outcome.kind != .busy {
                do {
                    try await api?.reportCheck(driveID: driveID, ok: ok, repaired: outcome.kind == .repaired, detail: outcome.detail)
                } catch {
                    self.log("Couldn't report the check to the server: \(error.localizedDescription)", error: true)
                }
            }
            self.reportRepair(outcome, drive: drive, driveID: driveID, automatic: automatic)
            self.onChange?()
        }
    }

    private func reportRepair(_ o: Repairer.Outcome, drive: String, driveID: String, automatic: Bool) {
        switch o.kind {
        case .healthy:
            log("\(drive) checked: no problems found.")
            Notifier.post("\(drive) checked", automatic
                ? "It wasn't ejected cleanly last time, but nothing is wrong. Good to go."
                : "No problems found.")
            if problem?.driveID == driveID { problem = nil }
        case .repaired:
            log("\(drive): problems found and fixed.\n\(o.detail)", error: true)
            Notifier.post("\(drive) repaired", "macOS found and fixed filesystem problems. If a playlist or track is missing in rekordbox, export it to the drive again.")
            problem = DriveProblem(driveID: driveID, driveName: drive, title: "\(drive) was repaired",
                                   message: "Filesystem problems were found and fixed. If a playlist or track is missing in rekordbox, export it to the drive again.")
        case .failed:
            log("\(drive): problems macOS couldn't fix.\n\(o.detail)", error: true)
            Notifier.post("\(drive) has errors that couldn't be fixed", "Copy off anything you need, then choose Erase Drive in DriveRelay and export your playlists from rekordbox again. The server keeps a snapshot of the old contents.")
            problem = DriveProblem(driveID: driveID, driveName: drive, title: "\(drive) has errors macOS couldn't fix",
                                   message: "Copy off anything you need, then click Erase Drive and export your playlists from rekordbox again. The server keeps a snapshot of the old contents, so nothing is lost for good.",
                                   offerErase: true, offerCheck: true)
        case .busy:
            log("Couldn't check \(drive): it's in use.\n\(o.detail)", error: true)
            problem = DriveProblem(driveID: driveID, driveName: drive, title: "Couldn't check \(drive) yet",
                                   message: "Something has files open on it. Quit rekordbox, then click Check Again. Otherwise it's checked next time it connects.",
                                   offerCheck: true)
            Notifier.post("Couldn't check \(drive) yet", "Something has files open on it. Quit rekordbox and click Check Again in DriveRelay.")
        case .notFound:
            log("\(drive) didn't appear on this Mac, so it wasn't checked. It will be checked next time.", error: true)
        case .nothingToCheck:
            log("\(drive) has no FAT32 or exFAT volume to check.")
        }
    }

    // MARK: handing the drive to another Mac

    private func handleHandoverRequest(_ o: [String: Any]) {
        guard let id = o["id"] as? String, !declinedRequests.contains(id) || o["force"] as? Bool == true else { return }
        let force = o["force"] as? Bool == true
        let user = (o["by_user"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? "Someone"
        let who = (o["by_client_name"] as? String).flatMap { $0.isEmpty ? nil : "\(user) on \($0)" } ?? user
        let remaining = Double((o["remaining_ms"] as? Int) ?? 30_000) / 1000
        handover = HandoverPrompt(id: id, who: who, force: force, deadline: Date().addingTimeInterval(remaining))
        log("\(who) wants \(currentDrive)\(force ? " now" : ""). Trying to eject…")
        handoverTimer?.cancel()
        // Hand over on our own terms just before the server would cut us off.
        handoverTimer = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(max(remaining - 4, 0.5) * 1_000_000_000))
            guard let self, !Task.isCancelled, self.handover?.id == id, !self.handingOver else { return }
            await self.forceHandover()
        }
        Task { await attemptHandover(force: force) }
    }

    private func attemptHandover(force: Bool) async {
        guard case let .connected(drive, serial, _, _) = state, !handingOver, let h = handover else { return }
        let res = await Task.detached { Ejector.eject(serial: serial) }.value
        guard handover?.id == h.id, !handingOver else { return }
        switch res {
        case .ejected, .noDisk:
            handingOver = true
            state = .ejecting(drive)
            log("Ejected \(drive) safely; handing it to \(h.who).")
            finishDisconnect()
        case .busy(let msg), .failed(let msg):
            if force {
                await forceHandover()
                return
            }
            handover?.busyMessage = msg
            let secs = max(Int(h.deadline.timeIntervalSinceNow.rounded()), 0)
            Notifier.post("\(h.who) wants \(drive)", "It's still in use. Save your work and click Hand Over in DriveRelay, or Keep Using. It's handed over automatically in \(secs) seconds.")
            log("Can't eject yet: \(msg)", error: true)
        }
    }

    /// "Hand Over Now": eject, closing open files if needed.
    func handOverNow() {
        Task { await forceHandover() }
    }

    private func forceHandover() async {
        guard case let .connected(drive, serial, _, _) = state, !handingOver else { return }
        let who = handover?.who ?? "the other Mac"
        handingOver = true
        state = .ejecting(drive)
        log("Handing \(drive) to \(who)…")
        var res = await Task.detached { Ejector.eject(serial: serial) }.value
        if case .busy = res { res = await Task.detached { Ejector.forceEject(serial: serial) }.value }
        switch res {
        case .ejected, .noDisk:
            finishDisconnect()
        case .busy(let m), .failed(let m):
            log("Couldn't unmount \(drive) (\(m)); disconnecting anyway. It will be checked on the other Mac.", error: true)
            if let p = process, p.isRunning { kill(p.processIdentifier, SIGUSR1) }
        }
    }

    /// "Keep Using": tell the other person no.
    func keepUsing() {
        guard let h = handover else { return }
        let api = self.api, sid = sessionID
        Task {
            do {
                try await api?.declineTakeover(sessionID: sid, reason: "\(ClientID.displayName) is still using it.")
                self.declinedRequests.insert(h.id)
                self.handoverTimer?.cancel()
                self.handover = nil
                self.log("Kept \(self.currentDrive); told \(h.who).")
            } catch {
                self.log("Couldn't decline: \(error.localizedDescription)", error: true)
                self.ejectMessage = "\(h.who) forced the take-over, so the drive will be handed over. Save your work now."
            }
        }
    }

    // MARK: disconnect

    /// Safe eject: unmount + eject through native DiskArbitration first. If anything still has files
    /// open we stop and report the blocking app; the connection stays up. Only after the OS lets go
    /// do we tell the engine to detach and release the lease.
    func safeDisconnect() {
        guard case let .connected(drive, serial, port, readOnly) = state else { return }
        state = .ejecting(drive)
        ejectMessage = nil
        log("Ejecting \(drive)…")
        Task {
            let result = await Task.detached { Ejector.eject(serial: serial) }.value
            switch result {
            case .ejected:
                self.log("Volume ejected cleanly.")
                self.finishDisconnect()
            case .noDisk:
                self.log("No mounted disk was found for this device.")
                self.finishDisconnect()
            case .busy(let msg):
                self.ejectMessage = "Can't eject yet: something is still using the drive.\n\(msg)\nClose the app that has files open (for example rekordbox) and try again."
                self.log("Eject refused: \(msg)", error: true)
                self.state = .connected(drive: drive, serial: serial, port: port, readOnly: readOnly)
            case .failed(let msg):
                self.ejectMessage = "Eject failed: \(msg)"
                self.log("Eject failed: \(msg)", error: true)
                self.state = .connected(drive: drive, serial: serial, port: port, readOnly: readOnly)
            }
        }
    }

    private func finishDisconnect() {
        stopRequested = true
        process?.interrupt() // SIGINT: engine detaches the USB device, then releases the lease cleanly
    }

    /// Cuts the connection without unmounting. The drive is checked and repaired next time it connects.
    func emergencyDisconnect() {
        guard let p = process, p.isRunning else { return }
        stopRequested = true
        kill(p.processIdentifier, SIGUSR1)
    }

    func dismissFailure() {
        if case .failed = state { state = .idle }
    }

    // MARK: helpers

    private func fail(_ msg: String) {
        log(msg, error: true)
        state = .failed(msg)
    }

    func log(_ text: String, error: Bool = false) {
        activity.insert(ActivityLine(text: text, isError: error), at: 0)
        if activity.count > 200 { activity.removeLast(activity.count - 200) }
    }
}
