import Foundation

/// Checks and repairs the FAT32/exFAT volumes on a connected virtual drive with macOS's own
/// tools (`diskutil repairVolume` → fsck_msdos / fsck_exfat). Runs automatically when the
/// server says the drive was not ejected cleanly last time, and on demand.
enum Repairer {
    struct VolumeResult: Equatable {
        var bsd: String
        var name: String
        var ok: Bool
        var repaired: Bool
        var busy: Bool
        var output: String
    }

    struct Outcome: Equatable {
        enum Kind: Equatable {
            case healthy       // checked, nothing wrong
            case repaired      // problems found and fixed
            case failed        // problems macOS could not fix
            case busy          // something kept the volume open; try again later
            case notFound      // the drive never appeared
            case nothingToCheck // raw drive or no FAT/exFAT volume
        }
        var kind: Kind
        var volumes: [VolumeResult]
        var detail: String
    }

    // MARK: pure helpers (unit-tested)

    /// Volumes worth checking on a whole disk, from `diskutil list -plist <disk>`.
    /// The EFI system partition of a GPT disk is skipped; so are partitions with no filesystem.
    static func candidateVolumes(inList plist: [String: Any]) -> [(bsd: String, name: String)] {
        var out: [(bsd: String, name: String)] = []
        for whole in plist["AllDisksAndPartitions"] as? [[String: Any]] ?? [] {
            let parts = whole["Partitions"] as? [[String: Any]] ?? []
            if parts.isEmpty, let id = whole["DeviceIdentifier"] as? String, whole["Content"] as? String != "GUID_partition_scheme",
               whole["Content"] as? String != "FDisk_partition_scheme" {
                // Unpartitioned ("superfloppy") disk with a filesystem directly on it.
                out.append((bsd: id, name: whole["VolumeName"] as? String ?? id))
            }
            for p in parts {
                guard let id = p["DeviceIdentifier"] as? String else { continue }
                let content = (p["Content"] as? String ?? "").lowercased()
                if content == "efi" || content.contains("apple_") { continue }
                out.append((bsd: id, name: p["VolumeName"] as? String ?? id))
            }
        }
        return out
    }

    static func isCheckableFilesystem(_ info: [String: Any]) -> Bool {
        let t = (info["FilesystemType"] as? String ?? "").lowercased()
        return t == "msdos" || t == "exfat"
    }

    /// Reads `diskutil repairVolume` output (which includes the fsck output).
    static func classify(status: Int32, output: String) -> (ok: Bool, repaired: Bool, busy: Bool) {
        let o = output.lowercased()
        let busy = o.contains("unable to unmount") || o.contains("couldn't unmount") || o.contains("could not unmount")
            || o.contains("failed to unmount") || o.contains("resource busy") || o.contains("in use by")
            || o.contains("dissented")
        if status != 0 {
            return (false, false, busy)
        }
        // fsck answers its own questions with "? yes". Clearing the dirty flag after an unclean
        // eject is routine and not worth telling anyone about; any other fix is.
        let fixes = o.split(separator: "\n").filter { line in
            line.trimmingCharacters(in: .whitespaces).hasSuffix("? yes") && !line.contains("mark file system clean")
        }
        let changed = !fixes.isEmpty || o.contains("was repaired successfully") || o.contains("has been repaired")
        return (true, changed, false)
    }

    static func summarize(_ vols: [VolumeResult]) -> Outcome.Kind {
        if vols.isEmpty { return .nothingToCheck }
        if vols.contains(where: { !$0.ok && !$0.busy }) { return .failed }
        if vols.contains(where: { $0.busy }) { return .busy }
        if vols.contains(where: { $0.repaired }) { return .repaired }
        return .healthy
    }

    // MARK: live

    private static func plist(_ args: [String]) -> [String: Any]? {
        let r = Ejector.runStdout("/usr/sbin/diskutil", args)
        guard r.status == 0, !r.data.isEmpty else { return nil }
        return (try? PropertyListSerialization.propertyList(from: r.data, options: [], format: nil)) as? [String: Any]
    }

    /// Waits for the drive (by USB serial) to show up, then checks and repairs every FAT/exFAT
    /// volume on it, leaving the volumes mounted afterwards. Blocking; call off the main actor.
    static func checkAndRepair(serial: String, waitForDisk: TimeInterval = 60, log: (String) -> Void = { _ in }) -> Outcome {
        let deadline = Date().addingTimeInterval(waitForDisk)
        var disks: [String] = []
        while Date() < deadline {
            disks = Ejector.findDisks(serial: serial).0
            if !disks.isEmpty { break }
            Thread.sleep(forTimeInterval: 1)
        }
        guard !disks.isEmpty else {
            return Outcome(kind: .notFound, volumes: [], detail: "The drive did not appear on this Mac.")
        }
        // Give macOS a moment to probe and mount (it runs its own quick fsck while mounting).
        var candidates: [(bsd: String, name: String)] = []
        let settle = Date().addingTimeInterval(20)
        repeat {
            candidates = disks.flatMap { d in plist(["list", "-plist", "/dev/\(d)"]).map(candidateVolumes(inList:)) ?? [] }
            let infos = candidates.compactMap { plist(["info", "-plist", "/dev/\($0.bsd)"]) }
            let ready = !infos.isEmpty && infos.allSatisfy { !isCheckableFilesystem($0) || ($0["MountPoint"] as? String ?? "") != "" }
            if ready { break }
            Thread.sleep(forTimeInterval: 1)
        } while Date() < settle

        var results: [VolumeResult] = []
        for c in candidates {
            guard let info = plist(["info", "-plist", "/dev/\(c.bsd)"]), isCheckableFilesystem(info) else { continue }
            let name = (info["VolumeName"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? c.name
            var res = VolumeResult(bsd: c.bsd, name: name, ok: false, repaired: false, busy: false, output: "")
            for attempt in 1...4 {
                log("Checking \(name) (\(c.bsd))\(attempt > 1 ? ", attempt \(attempt)" : "")…")
                let r = Ejector.run("/usr/sbin/diskutil", ["repairVolume", "/dev/\(c.bsd)"])
                let v = classify(status: r.status, output: r.output)
                res = VolumeResult(bsd: c.bsd, name: name, ok: v.ok, repaired: v.repaired, busy: v.busy, output: r.output)
                if !v.busy { break }
                Thread.sleep(forTimeInterval: 3)
            }
            // repairVolume remounts on success; make sure the volume is back either way.
            if let after = plist(["info", "-plist", "/dev/\(c.bsd)"]), (after["MountPoint"] as? String ?? "").isEmpty {
                _ = Ejector.run("/usr/sbin/diskutil", ["mount", "/dev/\(c.bsd)"])
            }
            results.append(res)
        }
        let kind = summarize(results)
        let detail = results.map { r in
            let tail = r.output.split(separator: "\n").suffix(6).joined(separator: "\n")
            return "\(r.name) (\(r.bsd)): \(r.ok ? (r.repaired ? "repaired" : "ok") : (r.busy ? "busy" : "failed"))\n\(tail)"
        }.joined(separator: "\n\n")
        return Outcome(kind: kind, volumes: results, detail: detail)
    }
}
