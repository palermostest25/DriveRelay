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

    func testReadOnlyDriveCannotConnect() throws {
        let json = """
        {"id":"a","name":"x","capacity_bytes":1,"filesystem":"fat32","usb_serial":"S","access":"read","needs_check":false,"lease":{"state":"free"}}
        """.data(using: .utf8)!
        let d = JSONDecoder(); d.keyDecodingStrategy = .convertFromSnakeCase
        XCTAssertFalse(try d.decode(Drive.self, from: json).canConnect)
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
}
