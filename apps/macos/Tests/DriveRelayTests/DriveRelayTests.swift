import XCTest
@testable import DriveRelay

final class DriveRelayTests: XCTestCase {
    func testMissingBundledComponent() {
        XCTAssertEqual(UsbipComponent.status(in: URL(fileURLWithPath: "/nonexistent/DriveRelay.app")), .missing)
    }

    func testPackagedComponentSignatureAndTamperRejection() throws {
        guard let path = ProcessInfo.processInfo.environment["DRIVERELAY_TEST_APP"] else {
            throw XCTSkip("Runs against the finished DMG in macOS packaging CI")
        }
        let app = URL(fileURLWithPath: path)
        XCTAssertEqual(UsbipComponent.status(in: app), .ready)
        // Relocation must work, and modifying a signed resource must fail closed.
        let temporary = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: temporary) }
        let relocated = temporary.appendingPathComponent("Folder With Spaces/DriveRelay.app")
        let helper = UsbipComponent.appURL(in: relocated)
        try FileManager.default.createDirectory(at: helper.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.copyItem(at: UsbipComponent.appURL(in: app), to: helper)
        XCTAssertEqual(UsbipComponent.status(in: relocated), .ready)
        let plist = helper.appendingPathComponent("Contents/Info.plist")
        var data = try Data(contentsOf: plist)
        data.append(Data("\n<!-- modified -->\n".utf8))
        try data.write(to: plist)
        guard case .unsigned = UsbipComponent.status(in: relocated) else {
            return XCTFail("A modified USB component must not be accepted")
        }
    }

    func testServerAddressNormalisation() {
        XCTAssertEqual(ServerAddress.normalize("relay.local:8080")?.absoluteString, "http://relay.local:8080")
        XCTAssertEqual(ServerAddress.normalize("https://x.example.com/")?.absoluteString, "https://x.example.com")
        XCTAssertNil(ServerAddress.normalize(""))
        XCTAssertNil(ServerAddress.normalize("ftp://x"))
    }

    func testInsecureRemoteDetection() {
        XCTAssertFalse(ServerAddress.isInsecureRemote(URL(string: "http://192.168.1.5:8080")!))
        XCTAssertFalse(ServerAddress.isInsecureRemote(URL(string: "http://nas.local")!))
        XCTAssertFalse(ServerAddress.isInsecureRemote(URL(string: "http://172.20.1.1")!))
        XCTAssertFalse(ServerAddress.isInsecureRemote(URL(string: "http://100.100.1.1")!))
        XCTAssertTrue(ServerAddress.isInsecureRemote(URL(string: "http://example.com")!))
        XCTAssertTrue(ServerAddress.isInsecureRemote(URL(string: "http://172.32.0.1")!))
        XCTAssertFalse(ServerAddress.isInsecureRemote(URL(string: "https://example.com")!))
    }

    func testVersionComparison() {
        XCTAssertTrue(Version.isNewer("v0.2.0", than: "0.1.9"))
        XCTAssertFalse(Version.isNewer("v0.1.0", than: "0.1.0"))
        XCTAssertFalse(Version.isNewer("0.1.0", than: "0.2.0-dev"))
        XCTAssertTrue(Version.isNewer("1.0", than: "0.9.9"))
        XCTAssertTrue(Version.isNewer("v0.1.0-alpha.3", than: "0.1.0-alpha.2"))
        XCTAssertTrue(Version.isNewer("v0.1.0-alpha.10", than: "0.1.0-alpha.2"))
        XCTAssertTrue(Version.isNewer("v0.1.0", than: "0.1.0-alpha.3"))
        XCTAssertFalse(Version.isNewer("v0.1.0-alpha.2", than: "0.1.0-alpha.2"))
    }

    func testDriveDecodingFromServerJSON() throws {
        let json = """
        [{"id":"a","name":"Gig USB","capacity_bytes":8589934592,"used_bytes":65536,"filesystem":"fat32","usb_serial":"ABC123",
          "access":"write","needs_check":false,"lease":{"state":"free","epoch":3}}]
        """.data(using: .utf8)!
        let d = JSONDecoder()
        d.keyDecodingStrategy = .convertFromSnakeCase
        let drives = try d.decode([Drive].self, from: json)
        XCTAssertEqual(drives[0].usbSerial, "ABC123")
        XCTAssertTrue(drives[0].canConnect)
        XCTAssertEqual(drives[0].lease.epoch, 3)
    }

    func testFencedDriveCannotConnect() throws {
        let json = """
        {"id":"a","name":"x","capacity_bytes":1,"filesystem":"fat32","usb_serial":"S","access":"write","needs_check":true,"lease":{"state":"fenced"}}
        """.data(using: .utf8)!
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        let drive = try d.decode(Drive.self, from: json)
        XCTAssertTrue(drive.isFenced)
        XCTAssertFalse(drive.canConnect)
    }

    func testReadOnlyDriveCannotConnectWritableButCanConnectReadOnly() throws {
        let json = """
        {"id":"a","name":"x","capacity_bytes":1,"filesystem":"exfat","partition_scheme":"gpt","write_through":true,"usb_serial":"S","access":"read","needs_check":false,"lease":{"state":"free"}}
        """.data(using: .utf8)!
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        let drive = try d.decode(Drive.self, from: json)
        XCTAssertFalse(drive.canConnect)
        XCTAssertTrue(drive.canConnectReadOnly)
        XCTAssertEqual(drive.schemeLabel, "GPT")
        XCTAssertEqual(drive.writeThrough, true)
    }

    func testReplicatorSafetyFilterRejectsInternalAndVirtualDisks() {
        let virtSerials: Set<String> = ["DR1234567890ABCD"]
        let externalWhole: [String: Any] = ["Internal": false, "VirtualOrPhysical": "Physical", "MediaName": "SanDisk Extreme Pro"]
        let goodPart: [String: Any] = ["Internal": false, "WritableVolume": true, "ReadOnly": false, "MountPoint": "/Volumes/GIG_USB"]
        XCTAssertTrue(Replicator.isSafePhysicalTarget(diskInfo: goodPart, wholeDiskInfo: externalWhole, usbSerial: "SANDISK99", virtualSerials: virtSerials))

        // Must reject DriveRelay's own virtual USB drive by serial or name.
        XCTAssertFalse(Replicator.isSafePhysicalTarget(diskInfo: goodPart, wholeDiskInfo: externalWhole, usbSerial: "dr1234567890abcd", virtualSerials: virtSerials))
        let virtualNameWhole: [String: Any] = ["Internal": false, "VirtualOrPhysical": "Physical", "MediaName": "DriveRelay Virtual Flash Drive"]
        XCTAssertFalse(Replicator.isSafePhysicalTarget(diskInfo: goodPart, wholeDiskInfo: virtualNameWhole, usbSerial: "OTHER", virtualSerials: virtSerials))

        // Must reject internal system disks and root mount.
        let internalWhole: [String: Any] = ["Internal": true, "VirtualOrPhysical": "Physical", "MediaName": "APPLE SSD"]
        let rootPart: [String: Any] = ["Internal": true, "WritableVolume": true, "MountPoint": "/"]
        XCTAssertFalse(Replicator.isSafePhysicalTarget(diskInfo: rootPart, wholeDiskInfo: internalWhole, usbSerial: nil, virtualSerials: virtSerials))
        let roPart: [String: Any] = ["Internal": false, "WritableVolume": false, "ReadOnly": true, "MountPoint": "/Volumes/RO_STICK"]
        XCTAssertFalse(Replicator.isSafePhysicalTarget(diskInfo: roPart, wholeDiskInfo: externalWhole, usbSerial: "SANDISK99", virtualSerials: virtSerials))
    }

    func testReplicatorIncrementalVerifiedSyncAndMirror() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("driverelay-repl-test-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let src = root.appendingPathComponent("src")
        let dst = root.appendingPathComponent("dst")
        try FileManager.default.createDirectory(at: src.appendingPathComponent("PIONEER/rekordbox"), withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: dst, withIntermediateDirectories: true)

        try Data("export-pdb-bytes".utf8).write(to: src.appendingPathComponent("PIONEER/rekordbox/export.pdb"))
        try Data("hidden-meta".utf8).write(to: src.appendingPathComponent(".rekordbox_meta"))
        try Data("extra-on-dst".utf8).write(to: dst.appendingPathComponent("old-track.mp3"))

        // Pass 1: initial copy with SHA-256 verification (preserving extra file when deleteExtra == false).
        let s1 = try Replicator.sync(source: src, destination: dst, deleteExtra: false, verifyChecksums: true, isCancelled: { false }, onProgress: { _ in })
        XCTAssertEqual(s1.filesCopied, 2)
        XCTAssertEqual(s1.filesSkipped, 0)
        XCTAssertEqual(s1.filesDeleted, 0)
        XCTAssertEqual(try Data(contentsOf: dst.appendingPathComponent("PIONEER/rekordbox/export.pdb")), Data("export-pdb-bytes".utf8))
        XCTAssertEqual(try Data(contentsOf: dst.appendingPathComponent(".rekordbox_meta")), Data("hidden-meta".utf8))
        XCTAssertTrue(FileManager.default.fileExists(atPath: dst.appendingPathComponent("old-track.mp3").path))

        // Pass 2: incremental mirror skips unchanged files and removes extra file.
        let s2 = try Replicator.sync(source: src, destination: dst, deleteExtra: true, verifyChecksums: true, isCancelled: { false }, onProgress: { _ in })
        XCTAssertEqual(s2.filesCopied, 0)
        XCTAssertEqual(s2.filesSkipped, 2)
        XCTAssertEqual(s2.filesDeleted, 1)
        XCTAssertFalse(FileManager.default.fileExists(atPath: dst.appendingPathComponent("old-track.mp3").path))
    }

    func testOwnActiveLeaseCanReconnect() throws {
        let json = """
        {"id":"a","name":"x","capacity_bytes":1,"filesystem":"fat32","usb_serial":"S","access":"write","needs_check":false,"lease":{"state":"active","holder_client":"this-mac-1234"}}
        """.data(using: .utf8)!
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        let drive = try d.decode(Drive.self, from: json)
        XCTAssertTrue(drive.canConnect(clientID: "this-mac-1234"))
        XCTAssertFalse(drive.canConnect(clientID: "other-mac-5678"))
    }

    func testBSDNameDiscoveryBySerialInIORegistry() {
        let plist: [[String: Any]] = [
            [
                "USB Serial Number": "OTHER999",
                "IORegistryEntryChildren": [
                    ["BSD Name": "disk9", "Whole": true],
                ],
            ],
            [
                "USB Serial Number": "1C5E1FCD241F93E1",
                "IORegistryEntryChildren": [
                    [
                        "IORegistryEntryChildren": [
                            ["BSD Name": "disk7", "Whole": true, "IORegistryEntryChildren": [
                                ["BSD Name": "disk7s1", "Whole": false],
                            ]],
                        ],
                    ],
                ],
            ],
        ]
        XCTAssertEqual(Ejector.bsdNames(inIORegistry: plist, serial: "1c5e1fcd241f93e1"), ["disk7"])
        XCTAssertEqual(Ejector.bsdNames(inIORegistry: plist, serial: "MISSING"), [])
    }

    func testLiveEjectorOnMountedDrive() throws {
        guard let serial = ProcessInfo.processInfo.environment["DRIVERELAY_EJECT_TEST_SERIAL"],
              let expect = ProcessInfo.processInfo.environment["DRIVERELAY_EJECT_EXPECT"] else {
            throw XCTSkip("Runs against a live virtual USB mount during macOS CI")
        }
        let (disks, err) = Ejector.findDisks(serial: serial)
        XCTAssertNil(err)
        XCTAssertFalse(disks.isEmpty, "Ejector must find mounted USB whole disk for serial \(serial)")
        let res = Ejector.eject(serial: serial)
        switch expect {
        case "busy":
            guard case .busy = res else {
                return XCTFail("Expected .busy while a file is open, got \(res)")
            }
        case "ejected":
            XCTAssertEqual(res, .ejected)
        default:
            XCTFail("Unknown DRIVERELAY_EJECT_EXPECT=\(expect)")
        }
    }

    func testBSDNameDiscoveryBySerial() throws {
        // Shape of `system_profiler SPUSBDataType -json` output: devices nest under buses and hubs.
        let json = """
        {"SPUSBDataType":[{"_name":"USB31Bus","_items":[
          {"_name":"Hub","_items":[
            {"_name":"Other Stick","serial_num":"OTHER","Media":[{"bsd_name":"disk9"}]},
            {"_name":"Virtual Flash Drive","serial_num":"ABC123","Media":[{"bsd_name":"disk4","volumes":[{"bsd_name":"disk4s1"}]}]}
          ]}]}]}
        """.data(using: .utf8)!
        let obj = try JSONSerialization.jsonObject(with: json)
        XCTAssertEqual(Ejector.bsdNames(inProfiler: obj, serial: "abc123"), ["disk4"])
        XCTAssertEqual(Ejector.bsdNames(inProfiler: obj, serial: "NOPE"), [])
    }

    func testUpdaterSHA256Parsing() {
        let valid = "fb4579db72d0e668d9f2124c8b4a0e7613dff8f9002a81656cb4497e6e2b72e1  DriveRelay-0.1.0-alpha.3.dmg\n"
        XCTAssertEqual(
            Updater.parseSHA256File(valid, expectedFilename: "DriveRelay-0.1.0-alpha.3.dmg"),
            "fb4579db72d0e668d9f2124c8b4a0e7613dff8f9002a81656cb4497e6e2b72e1"
        )
        XCTAssertNil(Updater.parseSHA256File(valid, expectedFilename: "Other.dmg"))
        XCTAssertNil(Updater.parseSHA256File("not-a-hash  DriveRelay-0.1.0-alpha.3.dmg", expectedFilename: "DriveRelay-0.1.0-alpha.3.dmg"))
    }

    func testUpdaterReleaseSelection() {
        let makeRel: (String, Bool, Bool, Bool) -> Updater.GitHubRelease = { tag, draft, pre, hasSha in
            var assets = [
                Updater.GitHubAsset(name: "DriveRelay-\(tag.dropFirst()).dmg", size: 1000, browser_download_url: "https://example.com/\(tag).dmg"),
            ]
            if hasSha {
                assets.append(Updater.GitHubAsset(name: "DriveRelay-\(tag.dropFirst()).dmg.sha256", size: 95, browser_download_url: "https://example.com/\(tag).dmg.sha256"))
            }
            return Updater.GitHubRelease(tag_name: tag, html_url: "https://example.com/rel/\(tag)", body: "notes", draft: draft, prerelease: pre, published_at: "2026-12-15T00:00:00Z", assets: assets)
        }
        let releases = [
            makeRel("v0.2.0", true, false, true),         // draft -> skip
            makeRel("v0.1.0-alpha.5", false, true, false), // missing sha256 -> skip
            makeRel("v0.1.0-alpha.4", false, true, true),  // valid prerelease
            makeRel("v0.1.0", false, false, true),         // valid stable (beats alpha.4)
        ]
        XCTAssertEqual(Updater.selectUpdate(from: releases, currentVersion: "0.1.0-alpha.3", includePrereleases: true)?.tag, "v0.1.0")
        XCTAssertEqual(Updater.selectUpdate(from: [makeRel("v0.1.0-alpha.4", false, true, true)], currentVersion: "0.1.0-alpha.3", includePrereleases: false), nil)
        XCTAssertEqual(Updater.selectUpdate(from: [makeRel("v0.1.0-alpha.4", false, true, true)], currentVersion: "0.1.0-alpha.3", includePrereleases: true)?.tag, "v0.1.0-alpha.4")
    }

    func testLiveUpdaterDownloadVerifyAndInstall() async throws {
        guard let apiURLStr = ProcessInfo.processInfo.environment["DRIVERELAY_UPDATER_TEST_URL"],
              let apiURL = URL(string: apiURLStr),
              let badAPIURLStr = ProcessInfo.processInfo.environment["DRIVERELAY_UPDATER_BAD_URL"],
              let badAPIURL = URL(string: badAPIURLStr),
              let targetPath = ProcessInfo.processInfo.environment["DRIVERELAY_UPDATER_TARGET_APP"] else {
            throw XCTSkip("Runs against a local HTTP release server with the shipped DMG during macOS CI")
        }
        let targetApp = URL(fileURLWithPath: targetPath)
        let marker = targetApp.appendingPathComponent("Contents/Resources/OLD_VERSION_MARKER.txt")
        XCTAssertTrue(FileManager.default.fileExists(atPath: marker.path))

        // 1. Tampered SHA-256 must be rejected and leave target untouched.
        let badReleases = try await Updater.fetchReleases(from: badAPIURL)
        let badRel = try XCTUnwrap(Updater.selectUpdate(from: badReleases, currentVersion: "0.1.0-alpha.1", includePrereleases: true))
        do {
            _ = try await Updater.downloadAndStage(release: badRel, currentApp: targetApp, onProgress: { _ in }, onStage: {})
            XCTFail("Expected mismatched SHA-256 to fail verification")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("SHA-256"), "Unexpected error: \(error.localizedDescription)")
        }
        XCTAssertTrue(FileManager.default.fileExists(atPath: marker.path), "Failed update must not touch installed app")

        // 2. Valid DMG + matching SHA-256 must verify and atomically replace the target app.
        let goodReleases = try await Updater.fetchReleases(from: apiURL)
        let goodRel = try XCTUnwrap(Updater.selectUpdate(from: goodReleases, currentVersion: "0.1.0-alpha.1", includePrereleases: true))
        let staged = try await Updater.downloadAndStage(release: goodRel, currentApp: targetApp, onProgress: { _ in }, onStage: {})
        try Updater.scheduleReplaceAndRelaunch(stagedApp: staged.appURL, stagingRoot: staged.stagingRoot, targetApp: targetApp, relaunch: false)

        XCTAssertFalse(FileManager.default.fileExists(atPath: marker.path), "Old app bundle should be replaced by staged update")
        XCTAssertEqual(UsbipComponent.status(in: targetApp), .ready, "Replaced app must keep intact signed usbip.app")
        let verify = Ejector.run("/usr/bin/codesign", ["--verify", "--deep", "--strict", targetApp.path])
        XCTAssertEqual(verify.status, 0, "Replaced app failed codesign verify: \(verify.output)")
    }
}
