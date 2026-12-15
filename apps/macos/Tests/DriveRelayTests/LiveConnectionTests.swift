import XCTest
@testable import DriveRelay

/// Drives the app's real ConnectionManager against a live server and the bundled USB/IP
/// component during macOS CI (smoke-bundled-usbip.py sets the environment):
///   1. another computer asks for the drive while a file is open → the app asks, Keep Using declines;
///   2. a forced request → the app force-unmounts and hands over cleanly;
///   3. an emergency cut → next connect recovers the drive and the app checks & repairs it
///      by itself, clearing the server's needs_check flag.
@MainActor
final class LiveConnectionTests: XCTestCase {
    private func waitFor(_ what: String, timeout: TimeInterval = 45, _ cond: () -> Bool) async throws {
        let end = Date().addingTimeInterval(timeout)
        while Date() < end {
            if cond() { return }
            try await Task.sleep(nanoseconds: 250_000_000)
        }
        XCTFail("Timed out waiting for: \(what)")
        throw XCTSkip("aborting after timeout")
    }

    private func waitForAsync(_ what: String, timeout: TimeInterval = 45, _ cond: () async -> Bool) async throws {
        let end = Date().addingTimeInterval(timeout)
        while Date() < end {
            if await cond() { return }
            try await Task.sleep(nanoseconds: 500_000_000)
        }
        XCTFail("Timed out waiting for: \(what)")
        throw XCTSkip("aborting after timeout")
    }

    /// True once `path` is the root of a mounted, writable filesystem (not just a directory
    /// DiskArbitration created ahead of mounting).
    private func isWritableMount(_ path: String) -> Bool {
        var fs = statfs()
        guard statfs(path, &fs) == 0 else { return false }
        let mountedOn = withUnsafePointer(to: &fs.f_mntonname) {
            $0.withMemoryRebound(to: CChar.self, capacity: Int(MAXPATHLEN)) { String(cString: $0) }
        }
        return mountedOn == path && (fs.f_flags & UInt32(MNT_RDONLY)) == 0 && access(path, W_OK) == 0
    }

    private func dumpActivity(_ c: ConnectionManager) {
        for line in c.activity.reversed() { print("activity:", line.isError ? "!" : " ", line.text) }
    }

    func testLiveHandoverAndAutomaticRepair() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let server = env["DRIVERELAY_LIVE_SERVER"].flatMap(URL.init(string:)),
              let token = env["DRIVERELAY_LIVE_TOKEN"], let driveID = env["DRIVERELAY_LIVE_DRIVE"],
              let volume = env["DRIVERELAY_LIVE_VOLUME"] else {
            throw XCTSkip("Runs against a live server and virtual USB drive during macOS CI")
        }
        let api = API(base: server, token: token)
        func drive() async throws -> Drive {
            guard let d = try await api.drives().first(where: { $0.id == driveID }) else { throw APIError(message: "drive gone") }
            return d
        }
        let c = ConnectionManager()
        defer { dumpActivity(c) }
        let mount = "/Volumes/\(volume)"

        // --- connect, open a file so a plain eject is refused ---
        c.connect(drive: try await drive(), server: server, token: token)
        try await waitFor("connected and mounted") { c.state.connectedSerial != nil && isWritableMount(mount) }
        let busyPath = "\(mount)/handover-open.txt"
        var opened: FileHandle?
        try await waitFor("file opened on the drive", timeout: 20) {
            if FileManager.default.createFile(atPath: busyPath, contents: Data("open".utf8)) {
                opened = FileHandle(forWritingAtPath: busyPath)
            }
            return opened != nil
        }
        let busyHandle = try XCTUnwrap(opened)

        // --- 1. a polite request: the app can't eject, asks; Keep Using declines it ---
        let requester = "ci-booth-mac"
        var st = try await api.requestTakeover(driveID: driveID, clientID: requester, clientName: "CI Booth", force: false)
        XCTAssertEqual(st.state, "pending")
        XCTAssertEqual(st.holder?.attached, true)
        try await waitFor("hand-over prompt showing the drive is busy") { c.handover?.busyMessage != nil }
        XCTAssertEqual(c.handover?.who, "admin on CI Booth")
        XCTAssertNotNil(c.state.connectedSerial, "a polite request must not take the drive while it is in use")
        c.keepUsing()
        try await waitFor("prompt dismissed") { c.handover == nil }
        st = try await api.takeoverStatus(driveID: driveID, clientID: requester)
        XCTAssertEqual(st.state, "declined")
        XCTAssertNotNil(c.state.connectedSerial)

        // --- 2. forced: the app unmounts despite the open file and hands over cleanly ---
        st = try await api.requestTakeover(driveID: driveID, clientID: requester, clientName: "CI Booth", force: true)
        XCTAssertEqual(st.state, "pending")
        try await waitFor("forced hand-over completes", timeout: 60) { c.state == .idle }
        try? busyHandle.close()
        st = try await api.takeoverStatus(driveID: driveID, clientID: requester)
        XCTAssertEqual(st.state, "free", "the drive must be free for the requester after the hand-over")
        var d = try await drive()
        XCTAssertEqual(d.lease.state, "free")
        XCTAssertFalse(d.needsCheck, "a hand-over that unmounted first is a clean release")
        try await waitForAsync("old device gone") { Ejector.findDisks(serial: d.usbSerial).0.isEmpty }

        // --- 3. emergency cut, then reconnect: recovered and repaired with no admin step ---
        c.connect(drive: d, server: server, token: token)
        try await waitFor("connected again") { c.state.connectedSerial != nil && isWritableMount(mount) }
        let marker = "\(mount)/before-cut.txt"
        try Data("written before the cut\n".utf8).write(to: URL(fileURLWithPath: marker))
        sync()
        try await Task.sleep(nanoseconds: 1_000_000_000)
        c.emergencyDisconnect()
        try await waitFor("cut") { c.state == .idle }
        d = try await drive()
        XCTAssertEqual(d.lease.state, "fenced")
        XCTAssertTrue(d.canConnect, "a fenced drive must be connectable without an admin")
        try await waitForAsync("old device gone") { Ejector.findDisks(serial: d.usbSerial).0.isEmpty }
        // The volume vanished while mounted; let macOS settle before the next attach.
        try await Task.sleep(nanoseconds: 2_000_000_000)

        c.connect(drive: d, server: server, token: token)
        try await waitFor("connected after cut") { c.state.connectedSerial != nil }
        try await waitFor("automatic check started") { c.activity.contains { $0.text.hasPrefix("Checking") } }
        try await waitFor("automatic check finished", timeout: 120) { !c.isRepairing }
        d = try await drive()
        XCTAssertFalse(d.needsCheck, "the app must clear needs_check after a successful check: \(String(describing: c.problem))")
        if let p = c.problem { XCTAssertFalse(p.offerErase, "repair failed: \(p.message)") }
        XCTAssertTrue(c.activity.contains { $0.text.contains("checked") || $0.text.contains("fixed") })
        try await waitFor("volume back after the check") { isWritableMount(mount) }

        // --- clean up: safe eject ---
        c.safeDisconnect()
        try await waitFor("ejected", timeout: 60) { c.state == .idle }
        d = try await drive()
        XCTAssertEqual(d.lease.state, "free")
    }
}
