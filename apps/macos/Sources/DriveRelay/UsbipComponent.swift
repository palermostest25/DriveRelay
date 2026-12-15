import Foundation
import Security

/// Run the upstream app in place, preserving its signature, provisioning profile and USB entitlement.
enum UsbipComponent {
    static let entitlement = "com.apple.developer.usb.host-controller-interface"
    static let signingRequirement = "anchor apple generic and identifier \"net.karstx.usbip\" and certificate leaf[subject.OU] = \"DXEF6FH82Q\""

    /// The DriveRelay.app holding the component. Tests point this at a built app; the helper's
    /// signature is still verified either way.
    static var hostBundleURL: URL {
        if let p = ProcessInfo.processInfo.environment["DRIVERELAY_TEST_APP"], !p.isEmpty { return URL(fileURLWithPath: p) }
        return Bundle.main.bundleURL
    }

    static func appURL(in bundleURL: URL = hostBundleURL) -> URL {
        bundleURL.appendingPathComponent("Contents/Helpers/usbip.app", isDirectory: true)
    }

    static func binaryURL(in bundleURL: URL = hostBundleURL) -> URL {
        appURL(in: bundleURL).appendingPathComponent("Contents/MacOS/usbip-macos")
    }

    enum Status: Equatable {
        case missing
        case unsigned(String)
        case ready
        var isUsable: Bool { self == .ready }
        var description: String {
            switch self {
            case .missing: return "Bundled component missing — reinstall DriveRelay"
            case .unsigned(let why): return "Bundled component could not be verified: \(why)"
            case .ready: return "Included — original signature verified"
            }
        }
    }

    static func status(in bundleURL: URL = hostBundleURL) -> Status {
        guard FileManager.default.isExecutableFile(atPath: binaryURL(in: bundleURL).path) else { return .missing }
        var code: SecStaticCode?
        var requirement: SecRequirement?
        guard SecStaticCodeCreateWithPath(appURL(in: bundleURL) as CFURL, [], &code) == errSecSuccess,
              let code,
              SecRequirementCreateWithString(signingRequirement as CFString, [], &requirement) == errSecSuccess,
              let requirement,
              SecStaticCodeCheckValidity(code, SecCSFlags(rawValue: kSecCSCheckAllArchitectures | kSecCSStrictValidate), requirement) == errSecSuccess else {
            return .unsigned("the original developer signature is invalid; reinstall DriveRelay")
        }
        var info: CFDictionary?
        guard SecCodeCopySigningInformation(code, SecCSFlags(rawValue: kSecCSSigningInformation), &info) == errSecSuccess,
              let signingInfo = info as? [String: Any],
              let entitlements = signingInfo[kSecCodeInfoEntitlementsDict as String] as? [String: Any],
              entitlements[entitlement] as? Bool == true else {
            return .unsigned("the USB host-controller entitlement is missing")
        }
        return .ready
    }
}
