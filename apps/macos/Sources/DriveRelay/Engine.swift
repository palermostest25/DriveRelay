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
}

struct ActivityLine: Identifiable {
    let id = UUID()
    let date = Date()
    let text: String
    let isError: Bool
}

/// Runs the embedded `driverelay-engine` (the Go client: pinned-TLS bridge, lease heartbeat,
/// release) and drives the unmodified upstream usbip client through it. This type adds the
/// macOS-specific parts: Keychain credentials, native DiskArbitration safe eject, notifications.
@MainActor
final class ConnectionManager: ObservableObject {
    @Published private(set) var state: ConnState = .idle
    @Published private(set) var activity: [ActivityLine] = []
    @Published var ejectMessage: String?

    private var process: Process?
    private var stdoutBuffer = Data()
    private var lastError: String?
    private var releasedCleanly: Bool?
    private var currentDrive = ""
    private var currentSerial = ""
    private var currentReadOnly = false

    var symbolName: String {
        switch state {
        case .idle: return "externaldrive"
        case .connecting, .ejecting: return "externaldrive.badge.timemachine"
        case .connected: return "externaldrive.fill.badge.checkmark"
        case .failed: return "externaldrive.badge.exclamationmark"
        }
    }

    /// Location of the embedded engine. `DRIVERELAY_ENGINE` lets `swift run` use a locally built one.
    static var engineURL: URL? {
        if let p = ProcessInfo.processInfo.environment["DRIVERELAY_ENGINE"] { return URL(fileURLWithPath: p) }
        return Bundle.main.url(forAuxiliaryExecutable: "driverelay-engine")
    }

    // MARK: connect

    func connect(drive: Drive, server: URL, token: String, readOnly: Bool = false) {
        guard !state.isActive else { return }
        let componentStatus = UsbipComponent.status()
        guard componentStatus.isUsable else {
            fail(componentStatus.description)
            return
        }
        guard let engine = Self.engineURL else {
            fail("The embedded connection engine is missing from this app bundle.")
            return
        }
        currentDrive = drive.name
        currentSerial = drive.usbSerial
        currentReadOnly = readOnly
        lastError = nil
        releasedCleanly = nil
        ejectMessage = nil
        stdoutBuffer = Data()
        state = .connecting(drive.name)
        log("Connecting to \(drive.name)\(readOnly ? " (read-only)" : "")…")

        let p = Process()
        p.executableURL = engine
        var args = ["connect", "-json"]
        if readOnly { args.append("-readonly") }
        args.append(drive.id)
        p.arguments = args
        var env = ProcessInfo.processInfo.environment
        env["DRIVERELAY_SERVER"] = server.absoluteString
        env["DRIVERELAY_TOKEN"] = token
        env["DRIVERELAY_CLIENT_ID"] = ClientID.value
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
            log("Lease acquired (epoch \(o["epoch"] ?? "?"), \(ro ? "read-only" : "read-write")). Attaching USB device…")
            state = .connected(drive: currentDrive, serial: currentSerial, port: port, readOnly: ro)
            if o["resumed"] as? Bool == true {
                log("This Mac still held the previous lease; the drive is flagged for a check.", error: true)
            }
        case "device_started":
            log("USB device attached. It should appear in Finder shortly.")
        case "heartbeat_failed":
            let n = (o["count"] as? Int) ?? 0
            log("Server unreachable (\(n) missed heartbeat\(n == 1 ? "" : "s")).", error: true)
            if n == 2 { notify("DriveRelay can't reach the server", "\(currentDrive) may be fenced if this continues.") }
        case "heartbeat_recovered":
            log("Server reachable again.")
        case "tunnel_error":
            log("Tunnel: \(o["error"] as? String ?? "error")", error: true)
        case "lease_lost":
            lastError = "The server revoked this Mac's write lease. Do not trust the drive until an administrator recovers and checks it."
            notify("Drive disconnected", lastError!)
        case "usbip_exited":
            lastError = "The USB/IP component stopped unexpectedly."
            notify("Drive disconnected", lastError!)
        case "emergency":
            log("Emergency disconnect: the drive will be fenced.", error: true)
        case "error":
            lastError = o["error"] as? String
            log(lastError ?? "Unknown error", error: true)
        case "released":
            releasedCleanly = o["clean"] as? Bool
            log(releasedCleanly == true ? "Released. The server has flushed the drive." : "Released as an emergency disconnect; an administrator must recover the drive.", error: releasedCleanly != true)
        default:
            break
        }
    }

    private func terminated(status: Int32) {
        process = nil
        if releasedCleanly == true && status == 0 {
            state = .idle
        } else if state == .idle {
            // nothing to report
        } else {
            let msg = lastError ?? (releasedCleanly == false ? "Disconnected without a clean eject. An administrator must recover the drive." : "The connection ended unexpectedly (exit \(status)).")
            state = .failed(msg)
        }
        onChange?()
    }

    var onChange: (() -> Void)?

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
        process?.interrupt() // SIGINT: engine detaches the USB device, then releases the lease cleanly
    }

    /// Cuts the connection without unmounting. The drive is fenced and needs an administrator.
    func emergencyDisconnect() {
        guard let p = process, p.isRunning else { return }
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

    private func notify(_ title: String, _ body: String) {
        guard Bundle.main.bundleURL.pathExtension == "app" else { return }
        let c = UNMutableNotificationContent()
        c.title = title
        c.body = body
        c.sound = .default
        UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: UUID().uuidString, content: c, trigger: nil))
    }
}
