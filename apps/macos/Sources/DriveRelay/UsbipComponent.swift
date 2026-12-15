import Foundation

/// The upstream signed `usbip.app` (karstx/usbip-macos) is an external dependency: it holds Apple's
/// restricted IOUSBHostControllerInterface entitlement, which a rebuilt copy would lose, and its
/// repository has no licence permitting redistribution. We detect and verify it; we never bundle it.
enum UsbipComponent {
    static let appPath = "/Applications/usbip.app"
    static let binaryPath = "/Applications/usbip.app/Contents/MacOS/usbip-macos"
    static let releasesURL = URL(string: "https://github.com/karstx/usbip-macos/releases")!
    static let entitlement = "com.apple.developer.usb.host-controller-interface"

    enum Status: Equatable {
        case missing
        case unsigned(String)
        case ready
        var isUsable: Bool { self == .ready }
        var description: String {
            switch self {
            case .missing: return "Not installed"
            case .unsigned(let why): return "Installed but not verified: \(why)"
            case .ready: return "Installed and signature verified"
            }
        }
    }

    static func status() -> Status {
        guard FileManager.default.isExecutableFile(atPath: binaryPath) else { return .missing }
        let verify = Ejector.run("/usr/bin/codesign", ["--verify", "--deep", "--strict", appPath])
        guard verify.status == 0 else { return .unsigned("code signature is invalid (the app was modified)") }
        let ent = Ejector.run("/usr/bin/codesign", ["-d", "--entitlements", "-", "--xml", appPath])
        guard ent.output.contains(entitlement) else { return .unsigned("it lacks the USB host-controller entitlement") }
        return .ready
    }
}
