import Foundation

/// Finds the BSD disk(s) macOS created for our virtual USB device and ejects them through
/// `diskutil`, which unmounts every volume first and refuses (listing the blocking process)
/// if something still has files open. We never force.
enum Ejector {
    enum Result: Equatable {
        case ejected
        case noDisk            // macOS shows no disk for this device (nothing mounted)
        case busy(String)      // something is using the volume
        case failed(String)
    }

    /// Collects `bsd_name` of every Media entry under USB devices whose serial matches.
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

    static func run(_ path: String, _ args: [String]) -> (status: Int32, output: String) {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        let pipe = Pipe()
        p.standardOutput = pipe
        p.standardError = pipe
        do { try p.run() } catch { return (-1, error.localizedDescription) }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        return (p.terminationStatus, String(data: data, encoding: .utf8) ?? "")
    }

    static func eject(serial: String) -> Result {
        let prof = run("/usr/sbin/system_profiler", ["SPUSBDataType", "-json"])
        guard prof.status == 0, let data = prof.output.data(using: .utf8),
              let json = try? JSONSerialization.jsonObject(with: data) else {
            return .failed("Could not inspect USB devices (system_profiler failed).")
        }
        let disks = bsdNames(inProfiler: json, serial: serial)
        if disks.isEmpty { return .noDisk }
        for d in disks {
            let r = run("/usr/sbin/diskutil", ["eject", "/dev/\(d)"])
            if r.status != 0 {
                let msg = r.output.trimmingCharacters(in: .whitespacesAndNewlines)
                let lower = msg.lowercased()
                if lower.contains("dissented") || lower.contains("busy") || lower.contains("in use") || lower.contains("failed to unmount") {
                    return .busy(msg)
                }
                return .failed(msg)
            }
        }
        return .ejected
    }
}
