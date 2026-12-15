import Foundation
import CryptoKit

struct ExternalVolume: Identifiable, Equatable, Hashable, Sendable {
    var id: String { mountPath.path }
    let name: String
    let mountPath: URL
    let bsdWholeDisk: String
    let bsdPartition: String
    let filesystem: String
    let totalBytes: Int64
    let freeBytes: Int64
    let usbSerial: String?
    let isDriveRelayVirtual: Bool
}

struct ReplicationProgress: Sendable {
    let filesDone: Int
    let filesTotal: Int
    let bytesCopied: Int64
    let bytesTotal: Int64
    let currentFile: String
}

struct ReplicationSummary: Equatable, Sendable {
    let filesCopied: Int
    let filesSkipped: Int
    let filesDeleted: Int
    let bytesCopied: Int64
}

enum ReplicatorError: LocalizedError {
    case cancelled
    case insufficientSpace(needed: Int64, available: Int64)
    case verificationFailed(String)
    case unsafeTarget(String)
    case ioError(String)

    var errorDescription: String? {
        switch self {
        case .cancelled:
            return "Replication was cancelled."
        case .insufficientSpace(let needed, let available):
            return "Not enough free space on destination: need \(formatBytes(needed)) more, only \(formatBytes(available)) free."
        case .verificationFailed(let path):
            return "Checksum verification failed for \(path)."
        case .unsafeTarget(let msg):
            return "Refused unsafe target: \(msg)"
        case .ioError(let msg):
            return msg
        }
    }
}

/// Discovers external physical USB sticks (strictly filtering out internal/system disks and
/// DriveRelay's own virtual drives) and performs incremental, checksum-verified replication
/// preserving hidden rekordbox metadata and folder structure.
enum Replicator {
    private static let ignoredTopLevelNames: Set<String> = [
        ".Spotlight-V100",
        ".Trashes",
        ".fseventsd",
        ".TemporaryItems",
        ".DocumentRevisions-V100",
        "System Volume Information",
    ]

    /// Pure safety check: returns `true` ONLY for external, writable, mounted `/Volumes/*` targets
    /// that are NOT internal disks and NOT DriveRelay virtual drives.
    static func isSafePhysicalTarget(
        diskInfo: [String: Any],
        wholeDiskInfo: [String: Any],
        usbSerial: String?,
        virtualSerials: Set<String>
    ) -> Bool {
        if (diskInfo["Internal"] as? Bool) != false { return false }
        if (wholeDiskInfo["Internal"] as? Bool) != false { return false }
        if (wholeDiskInfo["VirtualOrPhysical"] as? String)?.lowercased() == "virtual" { return false }
        if (diskInfo["WritableVolume"] as? Bool) == false { return false }
        if (diskInfo["ReadOnly"] as? Bool) == true { return false }
        guard let mount = diskInfo["MountPoint"] as? String,
              mount.hasPrefix("/Volumes/"),
              mount != "/Volumes/" else {
            return false
        }
        let mediaName = (wholeDiskInfo["MediaName"] as? String ?? "") + " " + (wholeDiskInfo["IORegistryEntryName"] as? String ?? "")
        if mediaName.localizedCaseInsensitiveContains("Virtual Flash Drive") || mediaName.localizedCaseInsensitiveContains("DriveRelay") {
            return false
        }
        if let serial = usbSerial?.uppercased(), virtualSerials.contains(serial) {
            return false
        }
        return true
    }

    static func discoverPhysicalUSBVolumes(virtualSerials: Set<String>) -> [ExternalVolume] {
        let upperVirtual = Set(virtualSerials.map { $0.uppercased() })
        let res = Ejector.runStdout("/usr/sbin/diskutil", ["list", "-plist", "external", "physical"])
        guard res.status == 0, !res.data.isEmpty,
              let plist = try? PropertyListSerialization.propertyList(from: res.data, options: [], format: nil) as? [String: Any],
              let allDisks = plist["AllDisksAndPartitions"] as? [[String: Any]] else {
            return []
        }

        var out: [ExternalVolume] = []
        for whole in allDisks {
            guard let wholeID = whole["DeviceIdentifier"] as? String,
                  let wholeInfo = diskutilInfo(wholeID) else { continue }
            let serial = usbSerialForWholeDisk(wholeID)
            let partitions = whole["Partitions"] as? [[String: Any]] ?? []
            for part in partitions {
                guard let partID = part["DeviceIdentifier"] as? String,
                      let info = diskutilInfo(partID),
                      isSafePhysicalTarget(diskInfo: info, wholeDiskInfo: wholeInfo, usbSerial: serial, virtualSerials: upperVirtual),
                      let mount = info["MountPoint"] as? String else {
                    continue
                }
                let name = (info["VolumeName"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines)
                let fs = (info["FilesystemType"] as? String) ?? (info["FilesystemName"] as? String) ?? "unknown"
                let total = (info["TotalSize"] as? Int64) ?? Int64(info["TotalSize"] as? Int ?? 0)
                let free = (info["FreeSpace"] as? Int64) ?? Int64(info["FreeSpace"] as? Int ?? 0)
                out.append(ExternalVolume(
                    name: (name?.isEmpty == false ? name! : URL(fileURLWithPath: mount).lastPathComponent),
                    mountPath: URL(fileURLWithPath: mount),
                    bsdWholeDisk: wholeID,
                    bsdPartition: partID,
                    filesystem: fs,
                    totalBytes: total,
                    freeBytes: free,
                    usbSerial: serial,
                    isDriveRelayVirtual: false
                ))
            }
        }
        return out
    }

    static func mountedVirtualVolume(serial: String) -> ExternalVolume? {
        let (disks, _) = Ejector.findDisks(serial: serial)
        guard let wholeID = disks.first else { return nil }
        let res = Ejector.runStdout("/usr/sbin/diskutil", ["list", "-plist", "/dev/\(wholeID)"])
        guard res.status == 0, !res.data.isEmpty,
              let plist = try? PropertyListSerialization.propertyList(from: res.data, options: [], format: nil) as? [String: Any],
              let allDisks = plist["AllDisksAndPartitions"] as? [[String: Any]] else {
            return nil
        }
        for whole in allDisks {
            let partitions = whole["Partitions"] as? [[String: Any]] ?? []
            for part in partitions {
                guard let partID = part["DeviceIdentifier"] as? String,
                      let info = diskutilInfo(partID),
                      let mount = info["MountPoint"] as? String, !mount.isEmpty else { continue }
                let name = (info["VolumeName"] as? String) ?? URL(fileURLWithPath: mount).lastPathComponent
                let fs = (info["FilesystemType"] as? String) ?? "fat32"
                let total = (info["TotalSize"] as? Int64) ?? Int64(info["TotalSize"] as? Int ?? 0)
                let free = (info["FreeSpace"] as? Int64) ?? Int64(info["FreeSpace"] as? Int ?? 0)
                return ExternalVolume(
                    name: name,
                    mountPath: URL(fileURLWithPath: mount),
                    bsdWholeDisk: wholeID,
                    bsdPartition: partID,
                    filesystem: fs,
                    totalBytes: total,
                    freeBytes: free,
                    usbSerial: serial,
                    isDriveRelayVirtual: true
                )
            }
        }
        return nil
    }

    private static func diskutilInfo(_ dev: String) -> [String: Any]? {
        let r = Ejector.runStdout("/usr/sbin/diskutil", ["info", "-plist", dev])
        guard r.status == 0, !r.data.isEmpty else { return nil }
        return (try? PropertyListSerialization.propertyList(from: r.data, options: [], format: nil)) as? [String: Any]
    }

    private static func usbSerialForWholeDisk(_ wholeID: String) -> String? {
        let r = Ejector.runStdout("/usr/sbin/ioreg", ["-r", "-l", "-c", "IOUSBHostDevice", "-a"])
        guard r.status == 0, !r.data.isEmpty,
              let plist = try? PropertyListSerialization.propertyList(from: r.data, options: [], format: nil) else {
            return nil
        }
        func walk(_ node: Any, currentSerial: String?) -> String? {
            if let dict = node as? [String: Any] {
                var ser = currentSerial
                for key in ["USB Serial Number", "kUSBSerialNumberString", "Serial Number"] {
                    if let s = dict[key] as? String, !s.isEmpty {
                        ser = s.trimmingCharacters(in: .whitespacesAndNewlines)
                        break
                    }
                }
                if let bsd = dict["BSD Name"] as? String, bsd == wholeID, let ser {
                    return ser
                }
                for (_, v) in dict {
                    if let found = walk(v, currentSerial: ser) { return found }
                }
            } else if let arr = node as? [Any] {
                for v in arr {
                    if let found = walk(v, currentSerial: currentSerial) { return found }
                }
            }
            return nil
        }
        return walk(plist, currentSerial: nil)
    }

    // MARK: Incremental verified filesystem replication

    static func sync(
        source: URL,
        destination: URL,
        deleteExtra: Bool,
        verifyChecksums: Bool,
        isCancelled: () -> Bool,
        onProgress: (ReplicationProgress) -> Void
    ) throws -> ReplicationSummary {
        let fm = FileManager.default
        let srcPath = source.standardizedFileURL.path
        let dstPath = destination.standardizedFileURL.path
        if srcPath == dstPath {
            throw ReplicatorError.unsafeTarget("Source and destination are the same directory")
        }
        if dstPath == "/" || dstPath.hasPrefix("/System") || dstPath.hasPrefix("/Applications") || dstPath.hasPrefix("/Library") {
            throw ReplicatorError.unsafeTarget("Cannot replicate into system path \(dstPath)")
        }

        // 1. Scan source tree (keeping hidden files like rekordbox metadata, skipping macOS volume junk).
        struct FileItem {
            let relPath: String
            let srcURL: URL
            let isDir: Bool
            let size: Int64
            let mtime: Date?
        }
        var items: [FileItem] = []
        var totalBytes: Int64 = 0
        guard let enumerator = fm.enumerator(
            at: source,
            includingPropertiesForKeys: [.isDirectoryKey, .fileSizeKey, .contentModificationDateKey],
            options: []
        ) else {
            throw ReplicatorError.ioError("Cannot enumerate source \(source.path)")
        }
        while let url = enumerator.nextObject() as? URL {
            if isCancelled() { throw ReplicatorError.cancelled }
            let rel = url.standardizedFileURL.path.replacingOccurrences(of: srcPath + "/", with: "")
            let topComponent = rel.split(separator: "/").first.map(String.init) ?? ""
            if ignoredTopLevelNames.contains(topComponent) || url.lastPathComponent.hasPrefix("._") {
                if (try? url.resourceValues(forKeys: [.isDirectoryKey]).isDirectory) == true {
                    enumerator.skipDescendants()
                }
                continue
            }
            let vals = try url.resourceValues(forKeys: [.isDirectoryKey, .fileSizeKey, .contentModificationDateKey])
            let isDir = vals.isDirectory ?? false
            let size = Int64(vals.fileSize ?? 0)
            items.append(FileItem(relPath: rel, srcURL: url, isDir: isDir, size: size, mtime: vals.contentModificationDate))
            if !isDir { totalBytes += size }
        }

        // 2. Check free space delta needed on destination.
        var bytesNeeded: Int64 = 0
        for item in items where !item.isDir {
            let dstURL = destination.appendingPathComponent(item.relPath)
            let existingSize = Int64((try? dstURL.resourceValues(forKeys: [.fileSizeKey]).fileSize) ?? 0)
            if item.size > existingSize { bytesNeeded += (item.size - existingSize) }
        }
        if let volVals = try? destination.resourceValues(forKeys: [.volumeAvailableCapacityKey]),
           let avail = volVals.volumeAvailableCapacity,
           bytesNeeded > Int64(avail) {
            throw ReplicatorError.insufficientSpace(needed: bytesNeeded, available: Int64(avail))
        }

        // 3. Copy/verify incrementally.
        let fileItems = items.filter { !$0.isDir }
        let totalFiles = fileItems.count
        var filesDone = 0
        var filesCopied = 0
        var filesSkipped = 0
        var bytesProgressed: Int64 = 0
        var bytesTransferred: Int64 = 0

        for item in items where item.isDir {
            if isCancelled() { throw ReplicatorError.cancelled }
            let dstDir = destination.appendingPathComponent(item.relPath)
            if !fm.fileExists(atPath: dstDir.path) {
                try fm.createDirectory(at: dstDir, withIntermediateDirectories: true)
            }
        }

        for item in fileItems {
            if isCancelled() { throw ReplicatorError.cancelled }
            let dstURL = destination.appendingPathComponent(item.relPath)
            try fm.createDirectory(at: dstURL.deletingLastPathComponent(), withIntermediateDirectories: true)

            onProgress(ReplicationProgress(
                filesDone: filesDone,
                filesTotal: totalFiles,
                bytesCopied: bytesProgressed,
                bytesTotal: totalBytes,
                currentFile: item.relPath
            ))

            if try isUpToDate(src: item.srcURL, dst: dstURL, size: item.size, mtime: item.mtime, verifyHash: verifyChecksums) {
                filesSkipped += 1
                filesDone += 1
                bytesProgressed += item.size
                continue
            }

            let srcHash = try streamCopy(from: item.srcURL, to: dstURL, isCancelled: isCancelled)
            if verifyChecksums {
                let dstHash = try sha256File(dstURL, isCancelled: isCancelled)
                if srcHash != dstHash {
                    throw ReplicatorError.verificationFailed(item.relPath)
                }
            }
            if let mtime = item.mtime {
                try? fm.setAttributes([.modificationDate: mtime], ofItemAtPath: dstURL.path)
            }
            filesCopied += 1
            filesDone += 1
            bytesProgressed += item.size
            bytesTransferred += item.size
        }

        // 4. Optional mirror delete of extra files not in source.
        var filesDeleted = 0
        if deleteExtra {
            let keepRel = Set(items.map { $0.relPath })
            if let dstEnum = fm.enumerator(at: destination, includingPropertiesForKeys: [.isDirectoryKey], options: []) {
                var toRemove: [URL] = []
                while let url = dstEnum.nextObject() as? URL {
                    if isCancelled() { throw ReplicatorError.cancelled }
                    let rel = url.standardizedFileURL.path.replacingOccurrences(of: dstPath + "/", with: "")
                    let topComponent = rel.split(separator: "/").first.map(String.init) ?? ""
                    if ignoredTopLevelNames.contains(topComponent) || url.lastPathComponent.hasPrefix("._") {
                        if (try? url.resourceValues(forKeys: [.isDirectoryKey]).isDirectory) == true {
                            dstEnum.skipDescendants()
                        }
                        continue
                    }
                    if !keepRel.contains(rel) {
                        toRemove.append(url)
                    }
                }
                for url in toRemove.reversed() {
                    if fm.fileExists(atPath: url.path) {
                        try fm.removeItem(at: url)
                        filesDeleted += 1
                    }
                }
            }
        }

        onProgress(ReplicationProgress(
            filesDone: totalFiles,
            filesTotal: totalFiles,
            bytesCopied: totalBytes,
            bytesTotal: totalBytes,
            currentFile: "Complete"
        ))
        return ReplicationSummary(
            filesCopied: filesCopied,
            filesSkipped: filesSkipped,
            filesDeleted: filesDeleted,
            bytesCopied: bytesTransferred
        )
    }

    private static func isUpToDate(src: URL, dst: URL, size: Int64, mtime: Date?, verifyHash: Bool) throws -> Bool {
        guard FileManager.default.fileExists(atPath: dst.path) else { return false }
        let vals = try dst.resourceValues(forKeys: [.fileSizeKey, .contentModificationDateKey])
        guard Int64(vals.fileSize ?? -1) == size else { return false }
        if verifyHash {
            return try sha256File(src, isCancelled: { false }) == sha256File(dst, isCancelled: { false })
        }
        if let sm = mtime, let dm = vals.contentModificationDate {
            return abs(sm.timeIntervalSince(dm)) <= 2.5 // FAT32 has 2-second mtime resolution
        }
        return false
    }

    private static func streamCopy(from src: URL, to dst: URL, isCancelled: () -> Bool) throws -> String {
        let reader = try FileHandle(forReadingFrom: src)
        defer { try? reader.close() }
        FileManager.default.createFile(atPath: dst.path, contents: nil)
        let writer = try FileHandle(forWritingTo: dst)
        defer { try? writer.close() }
        try writer.truncate(atOffset: 0)

        var hasher = SHA256()
        while true {
            if isCancelled() { throw ReplicatorError.cancelled }
            let chunk = try reader.read(upToCount: 1 << 20) ?? Data()
            if chunk.isEmpty { break }
            hasher.update(data: chunk)
            try writer.write(contentsOf: chunk)
        }
        try writer.synchronize()
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    private static func sha256File(_ url: URL, isCancelled: () -> Bool) throws -> String {
        let reader = try FileHandle(forReadingFrom: url)
        defer { try? reader.close() }
        var hasher = SHA256()
        while true {
            if isCancelled() { throw ReplicatorError.cancelled }
            let chunk = try reader.read(upToCount: 1 << 20) ?? Data()
            if chunk.isEmpty { break }
            hasher.update(data: chunk)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }
}
