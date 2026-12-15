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

    func testFencedDriveConnectsAndIsRepairedAutomatically() throws {
        let json = """
        {"id":"a","name":"x","capacity_bytes":1,"filesystem":"fat32","usb_serial":"S","access":"write","needs_check":true,"lease":{"state":"fenced"}}
        """.data(using: .utf8)!
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        let drive = try d.decode(Drive.self, from: json)
        XCTAssertTrue(drive.isFenced)
        // The server recovers a fenced drive on connect; the app then checks and repairs it.
        XCTAssertTrue(drive.canConnect)
        XCTAssertFalse(drive.heldByOther(clientID: "me"))
    }

    func testDriveHeldByAnotherMacOffersTakeOver() throws {
        let json = """
        {"id":"a","name":"Gig USB","capacity_bytes":1,"filesystem":"fat32","usb_serial":"S","access":"write","needs_check":false,
         "lease":{"state":"active","holder_client":"studio-1234","epoch":4},
         "holder":{"user":"alice","client_name":"Studio Mac","since_ms":1760000000000,"read_only":false,"attached":true},
         "takeover":{"id":"t1","drive_id":"a","by_user_id":"u2","by_user":"bob","by_client_name":"Booth Mac","force":false,
                     "state":"pending","created_at_ms":1,"deadline_ms":2,"remaining_ms":27000}}
        """.data(using: .utf8)!
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        let drive = try d.decode(Drive.self, from: json)
        XCTAssertFalse(drive.canConnect(clientID: "me"))
        XCTAssertTrue(drive.heldByOther(clientID: "me"))
        XCTAssertFalse(drive.heldByOther(clientID: "studio-1234"))
        XCTAssertEqual(drive.holder?.label, "alice on Studio Mac")
        XCTAssertEqual(drive.takeover?.requesterLabel, "bob on Booth Mac")
        XCTAssertEqual(drive.takeover?.remainingMs, 27000)
    }

    func testTakeoverAndSessionStatusDecoding() throws {
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        let st = try d.decode(TakeoverStatus.self, from: """
        {"state":"declined","message":"Still exporting","holder":{"user":"alice","read_only":false,"attached":true},
         "request":{"id":"t","by_user":"bob","force":false,"state":"declined","remaining_ms":0},"lease":{"state":"active","epoch":3}}
        """.data(using: .utf8)!)
        XCTAssertEqual(st.state, "declined")
        XCTAssertEqual(st.message, "Still exporting")
        XCTAssertEqual(st.holder?.label, "alice")
        let ss = try d.decode(SessionStatusInfo.self, from: """
        {"active":false,"closed_reason":"taken_over","taken_over":{"by":"bob","by_client":"Booth Mac","forced":true,"from":"alice"}}
        """.data(using: .utf8)!)
        XCTAssertFalse(ss.active)
        XCTAssertEqual(ss.closedReason, "taken_over")
        XCTAssertEqual(ss.takenOverBy, "bob on Booth Mac")
    }

    func testRepairOutputClassification() {
        let clean = """
        Started file system repair on disk4s1 DRSMOKE
        ** Phase 1 - Preparing FAT
        ** Phase 2 - Checking Directories
        ** Phase 3 - Checking for Orphan Clusters
        12 files, 261856 KiB free (523712 clusters)
        File system check exit code is 0
        Finished file system repair on disk4s1 DRSMOKE
        """
        XCTAssertTrue(Repairer.classify(status: 0, output: clean) == (true, false, false))
        let dirtyOnly = clean.replacingOccurrences(of: "12 files", with: "MARK FILE SYSTEM CLEAN? yes\n***** FILE SYSTEM WAS MODIFIED *****\n12 files")
        XCTAssertTrue(Repairer.classify(status: 0, output: dirtyOnly) == (true, false, false), "clearing the dirty flag alone is routine")
        let fixed = clean.replacingOccurrences(of: "12 files", with: "Cluster chain starting at 7 continues with cluster out of range\nTruncate? yes\nLost cluster chain at cluster 9\nReclaim? yes\n***** FILE SYSTEM WAS MODIFIED *****\n12 files")
        XCTAssertTrue(Repairer.classify(status: 0, output: fixed) == (true, true, false))
        XCTAssertTrue(Repairer.classify(status: 0, output: "Checking volume\nThe volume EXFATG was repaired successfully.\n") == (true, true, false))
        XCTAssertTrue(Repairer.classify(status: 1, output: "File system check exit code is 8\nError: -69845: File system verify or repair failed") == (false, false, false))
        XCTAssertTrue(Repairer.classify(status: 1, output: "Unable to unmount volume for repair") == (false, false, true))
        let vols = [Repairer.VolumeResult(bsd: "disk4s1", name: "A", ok: true, repaired: false, busy: false, output: "")]
        XCTAssertEqual(Repairer.summarize(vols), .healthy)
        XCTAssertEqual(Repairer.summarize(vols + [.init(bsd: "disk4s2", name: "B", ok: true, repaired: true, busy: false, output: "")]), .repaired)
        XCTAssertEqual(Repairer.summarize(vols + [.init(bsd: "disk4s2", name: "B", ok: false, repaired: false, busy: true, output: "")]), .busy)
        XCTAssertEqual(Repairer.summarize(vols + [.init(bsd: "disk4s2", name: "B", ok: false, repaired: false, busy: false, output: "")]), .failed)
        XCTAssertEqual(Repairer.summarize([]), .nothingToCheck)
    }

    func testRepairCandidatesSkipEFIAndFindSuperfloppy() {
        let gpt: [String: Any] = ["AllDisksAndPartitions": [[
            "DeviceIdentifier": "disk4", "Content": "GUID_partition_scheme",
            "Partitions": [
                ["DeviceIdentifier": "disk4s1", "Content": "EFI", "VolumeName": "EFI"],
                ["DeviceIdentifier": "disk4s2", "Content": "Microsoft Basic Data", "VolumeName": "EXFATG"],
            ],
        ]]]
        XCTAssertEqual(Repairer.candidateVolumes(inList: gpt).map { $0.bsd }, ["disk4s2"])
        let mbr: [String: Any] = ["AllDisksAndPartitions": [[
            "DeviceIdentifier": "disk5", "Content": "FDisk_partition_scheme",
            "Partitions": [["DeviceIdentifier": "disk5s1", "Content": "DOS_FAT_32", "VolumeName": "DJUSB"]],
        ]]]
        XCTAssertEqual(Repairer.candidateVolumes(inList: mbr).map { $0.name }, ["DJUSB"])
        let bare: [String: Any] = ["AllDisksAndPartitions": [["DeviceIdentifier": "disk6", "Content": "", "VolumeName": "RAWFAT"]]]
        XCTAssertEqual(Repairer.candidateVolumes(inList: bare).map { $0.bsd }, ["disk6"])
        XCTAssertTrue(Repairer.isCheckableFilesystem(["FilesystemType": "msdos"]))
        XCTAssertTrue(Repairer.isCheckableFilesystem(["FilesystemType": "exfat"]))
        XCTAssertFalse(Repairer.isCheckableFilesystem(["FilesystemType": "apfs"]))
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
