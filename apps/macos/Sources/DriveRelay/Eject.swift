import Foundation

/// Finds the BSD whole-disk(s) macOS created for our virtual USB device and ejects them through
/// `diskutil`, which unmounts every volume first and refuses (listing the blocking process)
/// if something still has files open. We never force.
enum Ejector {
    enum Result: Equatable {
        case ejected
        case noDisk            // macOS shows no disk for this device (nothing mounted)
        case busy(String)      // something is using the volume
        case failed(String)
    }

    /// Collects whole-disk `BSD Name` entries from `ioreg -r -c IOUSBHostDevice -a` plist output
    /// under any USB device whose serial matches. Works across macOS 13 through macOS 26+, including
    /// virtual `IOUSBHostControllerInterface` devices where `SPUSBDataType` may be empty.
    static func bsdNames(inIORegistry plist: Any, serial: String) -> [String] {
        var wholeDisks: [String] = []
        var fallbackDisks: [String] = []
        func walk(_ node: Any, matched: Bool) {
            if let dict = node as? [String: Any] {
                var m = matched
                if !m {
                    for key in ["USB Serial Number", "kUSBSerialNumberString"] {
                        if let s = dict[key] as? String, s.caseInsensitiveCompare(serial) == .orderedSame {
                            m = true
                            break
                        }
                    }
                }
                if m, let bsd = dict["BSD Name"] as? String, bsd.hasPrefix("disk") {
                    if dict["Whole"] as? Bool == true {
                        wholeDisks.append(bsd)
                    } else if dict["Whole"] == nil {
                        fallbackDisks.append(bsd)
                    }
                }
                for (_, v) in dict { walk(v, matched: m) }
            } else if let arr = node as? [Any] {
                for v in arr { walk(v, matched: matched) }
            }
        }
        walk(plist, matched: false)
        let chosen = wholeDisks.isEmpty ? fallbackDisks : wholeDisks
        return Array(Set(chosen)).sorted()
    }

    /// Fallback parser for `system_profiler SPUSBDataType/SPUSBHostDataType -json` output.
    static func bsdNames(inProfiler json: Any, serial: String) -> [String] {
        var out: [String] = []
        func walk(_ node: Any, matched: Bool) {
            if let dict = node as? [String: Any] {
                var m = matched
                if let s = dict["serial_num"] as? String, s.caseInsensitiveCompare(serial) == .orderedSame { m = true }
                if m, let media = dict["Media"] as? [[String: Any]] {
                    for item in media { if let b = item["bsd_name"] as? String { out.append(b) } }
                }
                for (_, v) in dict { walk(v, matched: m) }
            } else if let arr = node as? [Any] {
                for v in arr { walk(v, matched: matched) }
            }
        }
        walk(json, matched: false)
        return Array(Set(out)).sorted()
    }

    static func runData(_ path: String, _ args: [String]) -> (status: Int32, data: Data) {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        let pipe = Pipe()
        p.standardOutput = pipe
        p.standardError = pipe
        do { try p.run() } catch { return (-1, Data(error.localizedDescription.utf8)) }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        return (p.terminationStatus, data)
    }

    static func run(_ path: String, _ args: [String]) -> (status: Int32, output: String) {
        let r = runData(path, args)
        return (r.status, String(data: r.data, encoding: .utf8) ?? "")
    }

    static func findDisks(serial: String) -> ([String], String?) {
        let reg = runData("/usr/sbin/ioreg", ["-r", "-c", "IOUSBHostDevice", "-a"])
        if reg.status == 0, !reg.data.isEmpty,
           let plist = try? PropertyListSerialization.propertyList(from: reg.data, options: [], format: nil) {
            let disks = bsdNames(inIORegistry: plist, serial: serial)
            if !disks.isEmpty { return (disks, nil) }
        }
        // Fallback for older or atypical USB stacks if ioreg didn't report IOMedia directly.
        let prof = runData("/usr/sbin/system_profiler", ["SPUSBHostDataType", "SPUSBDataType", "-json"])
        if prof.status == 0, !prof.data.isEmpty,
           let json = try? JSONSerialization.jsonObject(with: prof.data) {
            return (bsdNames(inProfiler: json, serial: serial), nil)
        }
        if reg.status != 0 && prof.status != 0 {
            return ([], "Could not inspect USB devices (ioreg and system_profiler failed).")
        }
        return ([], nil)
    }

    static func eject(serial: String) -> Result {
        let (disks, inspectErr) = findDisks(serial: serial)
        if let inspectErr { return .failed(inspectErr) }
        if disks.isEmpty { return .noDisk }
        for d in disks {
            let r = run("/usr/sbin/diskutil", ["eject", "/dev/\(d)"])
            if r.status != 0 {
                let msg = r.output.trimmingCharacters(in: .whitespacesAndNewlines)
                let lower = msg.lowercased()
                if lower.contains("dissented") || lower.contains("busy") || lower.contains("in use")
                    || lower.contains("failed to unmount") || lower.contains("timed out") {
                    return .busy(msg)
                }
                return .failed(msg)
            }
        }
        return .ejected
    }
}
