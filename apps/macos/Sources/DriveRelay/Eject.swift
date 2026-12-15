import Foundation
import IOKit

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

    /// Native IOKit lookup: enumerates whole `IOMedia` objects and walks ancestor services in
    /// `kIOServicePlane` looking for a matching USB or SCSI serial number.
    static func findDisksViaIOKit(serial: String) -> [String] {
        guard let matching = IOServiceMatching("IOMedia") else { return [] }
        var iter: io_iterator_t = 0
        guard IOServiceGetMatchingServices(kIOMainPortDefault, matching, &iter) == KERN_SUCCESS else {
            return []
        }
        defer { IOObjectRelease(iter) }

        var found: [String] = []
        while true {
            let media = IOIteratorNext(iter)
            if media == 0 { break }
            defer { IOObjectRelease(media) }

            guard let whole = IORegistryEntryCreateCFProperty(media, "Whole" as CFString, kCFAllocatorDefault, 0)?.takeRetainedValue() as? Bool,
                  whole,
                  let bsd = IORegistryEntryCreateCFProperty(media, "BSD Name" as CFString, kCFAllocatorDefault, 0)?.takeRetainedValue() as? String,
                  bsd.hasPrefix("disk") else {
                continue
            }
            if hasMatchingSerialInAncestors(entry: media, serial: serial) {
                found.append(bsd)
            }
        }
        return Array(Set(found)).sorted()
    }

    private static func hasMatchingSerialInAncestors(entry: io_registry_entry_t, serial: String) -> Bool {
        var queue: [io_registry_entry_t] = [entry]
        IOObjectRetain(entry)
        var visited = Set<UInt64>()
        defer {
            for obj in queue { IOObjectRelease(obj) }
        }

        var idx = 0
        while idx < queue.count && visited.count < 128 {
            let cur = queue[idx]
            idx += 1

            var entryID: UInt64 = 0
            if IORegistryEntryGetRegistryEntryID(cur, &entryID) == KERN_SUCCESS {
                if !visited.insert(entryID).inserted { continue }
            }

            if entryMatchesSerial(cur, serial: serial) {
                return true
            }

            var parentIter: io_iterator_t = 0
            if IORegistryEntryGetParentIterator(cur, kIOServicePlane, &parentIter) == KERN_SUCCESS {
                defer { IOObjectRelease(parentIter) }
                while true {
                    let parent = IOIteratorNext(parentIter)
                    if parent == 0 { break }
                    queue.append(parent) // ownership transferred to queue
                }
            }
        }
        return false
    }

    private static func entryMatchesSerial(_ entry: io_registry_entry_t, serial: String) -> Bool {
        for key in ["USB Serial Number", "kUSBSerialNumberString", "Serial Number"] {
            if let raw = IORegistryEntryCreateCFProperty(entry, key as CFString, kCFAllocatorDefault, 0)?.takeRetainedValue(),
               let s = raw as? String,
               s.trimmingCharacters(in: .whitespacesAndNewlines).caseInsensitiveCompare(serial) == .orderedSame {
                return true
            }
        }
        if let raw = IORegistryEntryCreateCFProperty(entry, "Device Characteristics" as CFString, kCFAllocatorDefault, 0)?.takeRetainedValue(),
           let dict = raw as? [String: Any],
           let s = dict["Serial Number"] as? String,
           s.trimmingCharacters(in: .whitespacesAndNewlines).caseInsensitiveCompare(serial) == .orderedSame {
            return true
        }
        return false
    }

    /// Collects whole-disk `BSD Name` entries from `ioreg -r -l -c IOUSBHostDevice -a` plist output
    /// under any USB device whose serial matches.
    static func bsdNames(inIORegistry plist: Any, serial: String) -> [String] {
        var wholeDisks: [String] = []
        var fallbackDisks: [String] = []
        func walk(_ node: Any, matched: Bool) {
            if let dict = node as? [String: Any] {
                var m = matched
                if !m {
                    for key in ["USB Serial Number", "kUSBSerialNumberString", "Serial Number"] {
                        if let s = dict[key] as? String,
                           s.trimmingCharacters(in: .whitespacesAndNewlines).caseInsensitiveCompare(serial) == .orderedSame {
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

    static func runStdout(_ path: String, _ args: [String]) -> (status: Int32, data: Data) {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        let out = Pipe()
        p.standardOutput = out
        p.standardError = FileHandle.nullDevice
        do { try p.run() } catch { return (-1, Data()) }
        let data = out.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        return (p.terminationStatus, data)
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

    static func findDisks(serial: String) -> ([String], String?) {
        let iokitDisks = findDisksViaIOKit(serial: serial)
        if !iokitDisks.isEmpty { return (iokitDisks, nil) }

        let reg = runStdout("/usr/sbin/ioreg", ["-r", "-l", "-c", "IOUSBHostDevice", "-a"])
        if reg.status == 0, !reg.data.isEmpty,
           let plist = try? PropertyListSerialization.propertyList(from: reg.data, options: [], format: nil) {
            let disks = bsdNames(inIORegistry: plist, serial: serial)
            if !disks.isEmpty { return (disks, nil) }
        }

        let prof = runStdout("/usr/sbin/system_profiler", ["SPUSBHostDataType", "SPUSBDataType", "-json"])
        if prof.status == 0, !prof.data.isEmpty,
           let json = try? JSONSerialization.jsonObject(with: prof.data) {
            return (bsdNames(inProfiler: json, serial: serial), nil)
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
