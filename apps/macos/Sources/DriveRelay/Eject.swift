import Foundation
import AppKit
import IOKit
import DiskArbitration

/// Finds the BSD whole-disk(s) macOS created for our virtual USB device via native IOKit
/// and safely unmounts + ejects them via native DiskArbitration (with `diskutil` fallback).
/// Never uses force unmount; if an app (e.g. rekordbox) has open files, returns `.busy` with
/// the blocking process when known.
enum Ejector {
    enum Result: Equatable, Sendable {
        case ejected
        case noDisk            // macOS shows no disk for this device (nothing mounted)
        case busy(String)      // something is using the volume
        case failed(String)
    }

    // MARK: Native IOKit whole-disk discovery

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

    // MARK: Fallback plist / profiler parsers (unit-tested)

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

    // MARK: Native DiskArbitration unmount + eject

    private final class DAResultBox {
        let sem = DispatchSemaphore(value: 0)
        var status: DAReturn = 0
        var hasDissenter = false
        var dissenterPID: pid_t = 0
        var dissenterText: String?
    }

    private static let daCallback: @convention(c) (DADisk, DADissenter?, UnsafeMutableRawPointer?) -> Void = { _, dissenter, context in
        guard let context else { return }
        let box = Unmanaged<DAResultBox>.fromOpaque(context).takeRetainedValue()
        if let dissenter {
            box.hasDissenter = true
            box.status = DADissenterGetStatus(dissenter)
            box.dissenterPID = DADissenterGetProcessID(dissenter)
            if let s = DADissenterGetStatusString(dissenter) as String? {
                box.dissenterText = s
            }
        }
        box.sem.signal()
    }

    private static func processName(pid: pid_t) -> String? {
        guard pid > 0 else { return nil }
        let r = run("/bin/ps", ["-p", "\(pid)", "-o", "comm="])
        if r.status == 0 {
            let trimmed = r.output.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty {
                return URL(fileURLWithPath: trimmed).lastPathComponent
            }
        }
        return nil
    }

    private static func describeDissenter(_ box: DAResultBox) -> String {
        var parts: [String] = []
        if let text = box.dissenterText, !text.isEmpty {
            parts.append(text)
        }
        if box.dissenterPID > 0 {
            if let name = processName(pid: box.dissenterPID) {
                parts.append("Blocked by \(name) (PID \(box.dissenterPID))")
            } else {
                parts.append("Blocked by PID \(box.dissenterPID)")
            }
        }
        if parts.isEmpty {
            parts.append("Volume is busy or dissented (status \(String(format: "0x%x", box.status)))")
        }
        return parts.joined(separator: " — ")
    }

    /// Safely unmounts every volume on `bsdWholeDisk` (never forced) and ejects it through
    /// native DiskArbitration. Returns `nil` if DiskArbitration is unavailable so the caller
    /// can fall back to `diskutil`.
    static func ejectBSDDiskViaDiskArbitration(_ bsdWholeDisk: String) -> Result? {
        guard let session = DASessionCreate(kCFAllocatorDefault) else { return nil }
        let queue = DispatchQueue(label: "app.driverelay.diskarbitration")
        DASessionSetDispatchQueue(session, queue)
        defer { DASessionSetDispatchQueue(session, nil) }

        let bsd = bsdWholeDisk.replacingOccurrences(of: "/dev/", with: "")
        guard let disk = DADiskCreateFromBSDName(kCFAllocatorDefault, session, bsd) else { return nil }

        // Step 1: Unmount whole disk cleanly (NEVER kDADiskUnmountOptionForce).
        let unmountBox = DAResultBox()
        let unmountCtx = Unmanaged.passRetained(unmountBox).toOpaque()
        DADiskUnmount(disk, DADiskUnmountOptions(kDADiskUnmountOptionWhole), daCallback, unmountCtx)
        if unmountBox.sem.wait(timeout: .now() + 25) == .timedOut {
            return .busy("Timed out waiting for \(bsd) to unmount cleanly")
        }
        if unmountBox.hasDissenter && unmountBox.status != DAReturn(truncatingIfNeeded: kDAReturnNotMounted) {
            return .busy(describeDissenter(unmountBox))
        }

        // Step 2: Eject the media (flushes device & issues SCSI START STOP UNIT eject).
        let ejectBox = DAResultBox()
        let ejectCtx = Unmanaged.passRetained(ejectBox).toOpaque()
        DADiskEject(disk, DADiskEjectOptions(kDADiskEjectOptionDefault), daCallback, ejectCtx)
        if ejectBox.sem.wait(timeout: .now() + 25) == .timedOut {
            return .busy("Timed out waiting for \(bsd) to eject cleanly")
        }
        if ejectBox.hasDissenter {
            let msg = describeDissenter(ejectBox)
            if ejectBox.status == DAReturn(truncatingIfNeeded: kDAReturnBusy)
                || ejectBox.status == DAReturn(truncatingIfNeeded: kDAReturnExclusiveAccess)
                || ejectBox.dissenterPID > 0 {
                return .busy(msg)
            }
            // Some raw/unmounted virtual disks have already vanished after unmount; confirm via IOKit/diskutil.
            let check = run("/usr/sbin/diskutil", ["info", "/dev/\(bsd)"])
            if check.status != 0 {
                return .ejected
            }
            return .failed(msg)
        }
        return .ejected
    }

    static func ejectBSDDisk(_ bsdWholeDisk: String) -> Result {
        if let daResult = ejectBSDDiskViaDiskArbitration(bsdWholeDisk) {
            return daResult
        }
        let bsd = bsdWholeDisk.replacingOccurrences(of: "/dev/", with: "")
        let r = run("/usr/sbin/diskutil", ["eject", "/dev/\(bsd)"])
        if r.status != 0 {
            let msg = r.output.trimmingCharacters(in: .whitespacesAndNewlines)
            let lower = msg.lowercased()
            if lower.contains("dissented") || lower.contains("busy") || lower.contains("in use")
                || lower.contains("failed to unmount") || lower.contains("timed out") {
                return .busy(msg)
            }
            return .failed(msg)
        }
        return .ejected
    }

    static func eject(serial: String) -> Result {
        let (disks, inspectErr) = findDisks(serial: serial)
        if let inspectErr { return .failed(inspectErr) }
        if disks.isEmpty { return .noDisk }
        for d in disks {
            let res = ejectBSDDisk(d)
            if res != .ejected { return res }
        }
        return .ejected
    }
}
