import Foundation
import AppKit
import CryptoKit
import Security
import UserNotifications

struct UpdateRelease: Equatable, Sendable {
    let tag: String
    let htmlURL: URL
    let dmgURL: URL
    let dmgName: String
    let dmgSize: Int64
    let sha256URL: URL
    let notes: String
    let prerelease: Bool
    let publishedAt: String
}

enum UpdateState: Equatable {
    case idle
    case checking
    case upToDate(current: String)
    case available(UpdateRelease)
    case downloading(UpdateRelease, progress: Double)
    case verifying(UpdateRelease)
    case installing(UpdateRelease)
    case failed(String)

    var availableRelease: UpdateRelease? {
        switch self {
        case .available(let r), .downloading(let r, _), .verifying(let r), .installing(let r):
            return r
        default:
            return nil
        }
    }

    var isBusy: Bool {
        switch self {
        case .checking, .downloading, .verifying, .installing: return true
        default: return false
        }
    }
}

/// Native macOS self-updater backed by GitHub Releases.
/// Downloads the release DMG + `.dmg.sha256`, verifies SHA-256, mounts read-only, validates the
/// staged bundle's signature, bundle ID, team identifier (when Developer ID signed), and nested
/// `usbip.app` signature + USB entitlement, then atomically replaces the installed app and relaunches.
@MainActor
final class Updater: ObservableObject {
    @Published private(set) var state: UpdateState = .idle
    @Published var autoCheck: Bool {
        didSet { UserDefaults.standard.set(autoCheck, forKey: "updater.autoCheck"); reschedule() }
    }
    @Published var autoInstall: Bool {
        didSet { UserDefaults.standard.set(autoInstall, forKey: "updater.autoInstall") }
    }
    @Published var includePrereleases: Bool {
        didSet { UserDefaults.standard.set(includePrereleases, forKey: "updater.includePrereleases") }
    }

    nonisolated static let defaultReleasesAPI = URL(string: "https://api.github.com/repos/palermostest25/DriveRelay/releases?per_page=15")!

    let releasesAPIURL: URL
    let currentVersionProvider: () -> String
    var canInterruptNow: () -> Bool = { true }

    private var timer: Timer?
    private var notifiedTag: String?

    init(
        releasesAPIURL: URL = Updater.defaultReleasesAPI,
        currentVersionProvider: @escaping () -> String = {
            Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0.0.0-dev"
        }
    ) {
        self.releasesAPIURL = releasesAPIURL
        self.currentVersionProvider = currentVersionProvider
        let defaults = UserDefaults.standard
        if defaults.object(forKey: "updater.autoCheck") == nil {
            defaults.set(true, forKey: "updater.autoCheck")
        }
        if defaults.object(forKey: "updater.includePrereleases") == nil {
            let cur = currentVersionProvider()
            defaults.set(cur.contains("-"), forKey: "updater.includePrereleases")
        }
        self.autoCheck = defaults.bool(forKey: "updater.autoCheck")
        self.autoInstall = defaults.bool(forKey: "updater.autoInstall")
        self.includePrereleases = defaults.bool(forKey: "updater.includePrereleases")
    }

    func startScheduledChecks() {
        reschedule()
        guard autoCheck else { return }
        Task {
            try? await Task.sleep(nanoseconds: 5_000_000_000)
            await self.check(background: true)
        }
    }

    private func reschedule() {
        timer?.invalidate()
        timer = nil
        guard autoCheck else { return }
        timer = Timer.scheduledTimer(withTimeInterval: 6 * 3600, repeats: true) { [weak self] _ in
            Task { @MainActor in await self?.check(background: true) }
        }
    }

    func check(background: Bool = false) async {
        guard !state.isBusy else { return }
        if !background { state = .checking }
        do {
            let current = currentVersionProvider()
            let releases = try await Self.fetchReleases(from: releasesAPIURL)
            guard let candidate = Self.selectUpdate(from: releases, currentVersion: current, includePrereleases: includePrereleases) else {
                if !background || state == .idle {
                    state = .upToDate(current: current)
                }
                return
            }
            state = .available(candidate)
            if background && notifiedTag != candidate.tag {
                notifiedTag = candidate.tag
                Self.notify("DriveRelay \(candidate.tag) is available", "Open DriveRelay to install the update.")
            }
            if background && autoInstall && canInterruptNow() {
                await downloadAndInstall(candidate)
            }
        } catch {
            if !background {
                state = .failed("Couldn't check for updates: \(error.localizedDescription)")
            }
        }
    }

    func downloadAndInstall(_ release: UpdateRelease) async {
        guard !state.isBusy else { return }
        guard canInterruptNow() else {
            state = .failed("Eject the connected virtual drive before installing an update.")
            return
        }
        let targetApp = Bundle.main.bundleURL
        guard targetApp.pathExtension == "app" else {
            state = .failed("Automatic installation only works from an installed DriveRelay.app bundle.")
            return
        }
        if let err = Self.checkTargetWritable(targetApp) {
            state = .failed(err)
            return
        }

        state = .downloading(release, progress: 0)
        do {
            let staged = try await Self.downloadAndStage(
                release: release,
                currentApp: targetApp,
                onProgress: { [weak self] p in
                    Task { @MainActor in self?.state = .downloading(release, progress: p) }
                },
                onStage: { [weak self] in
                    Task { @MainActor in self?.state = .verifying(release) }
                }
            )
            state = .installing(release)
            try Self.scheduleReplaceAndRelaunch(stagedApp: staged.appURL, stagingRoot: staged.stagingRoot, targetApp: targetApp, relaunch: true)
            NSApp.terminate(nil)
        } catch {
            state = .failed(error.localizedDescription)
        }
    }

    // MARK: - Release discovery & parsing (pure, unit-testable)

    struct GitHubAsset: Decodable {
        let name: String
        let size: Int64
        let browser_download_url: String
    }

    struct GitHubRelease: Decodable {
        let tag_name: String
        let html_url: String
        let body: String?
        let draft: Bool?
        let prerelease: Bool?
        let published_at: String?
        let assets: [GitHubAsset]?
    }

    nonisolated static func fetchReleases(from url: URL) async throws -> [GitHubRelease] {
        var req = URLRequest(url: url, timeoutInterval: 20)
        req.setValue("application/vnd.github+json", forHTTPHeaderField: "Accept")
        req.setValue("DriveRelay-Updater", forHTTPHeaderField: "User-Agent")
        let (data, resp) = try await URLSession.shared.data(for: req)
        guard let http = resp as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            throw APIError(message: "Update server returned HTTP \(code)")
        }
        if let list = try? JSONDecoder().decode([GitHubRelease].self, from: data) {
            return list
        }
        let single = try JSONDecoder().decode(GitHubRelease.self, from: data)
        return [single]
    }

    nonisolated static func selectUpdate(from releases: [GitHubRelease], currentVersion: String, includePrereleases: Bool) -> UpdateRelease? {
        var best: UpdateRelease?
        for rel in releases {
            if rel.draft == true { continue }
            let isPre = rel.prerelease == true || rel.tag_name.contains("-")
            if isPre && !includePrereleases { continue }
            guard Version.isNewer(rel.tag_name, than: currentVersion) else { continue }
            guard let parsed = parseRelease(rel) else { continue }
            if let existing = best {
                if Version.isNewer(parsed.tag, than: existing.tag) { best = parsed }
            } else {
                best = parsed
            }
        }
        return best
    }

    nonisolated static func parseRelease(_ rel: GitHubRelease) -> UpdateRelease? {
        guard let assets = rel.assets,
              let dmg = assets.first(where: { $0.name.hasSuffix(".dmg") }),
              let sha = assets.first(where: { $0.name == dmg.name + ".sha256" }),
              let htmlURL = URL(string: rel.html_url),
              let dmgURL = URL(string: dmg.browser_download_url),
              let shaURL = URL(string: sha.browser_download_url) else {
            return nil
        }
        return UpdateRelease(
            tag: rel.tag_name,
            htmlURL: htmlURL,
            dmgURL: dmgURL,
            dmgName: dmg.name,
            dmgSize: dmg.size,
            sha256URL: shaURL,
            notes: rel.body ?? "",
            prerelease: rel.prerelease == true || rel.tag_name.contains("-"),
            publishedAt: rel.published_at ?? ""
        )
    }

    /// Parses `shasum -a 256` output (`<64-hex>  <filename>`) and verifies filename match when present.
    nonisolated static func parseSHA256File(_ text: String, expectedFilename: String) -> String? {
        for rawLine in text.split(whereSeparator: \.isNewline) {
            let line = rawLine.trimmingCharacters(in: .whitespaces)
            if line.isEmpty { continue }
            let parts = line.split(maxSplits: 1, omittingEmptySubsequences: true, whereSeparator: \.isWhitespace)
            guard let first = parts.first else { continue }
            let hex = String(first).lowercased()
            guard hex.count == 64, hex.allSatisfy({ ("0"..."9").contains($0) || ("a"..."f").contains($0) }) else {
                continue
            }
            if parts.count == 2 {
                let name = String(parts[1]).trimmingCharacters(in: .whitespaces).trimmingCharacters(in: CharacterSet(charactersIn: "*"))
                if name == expectedFilename || URL(fileURLWithPath: name).lastPathComponent == expectedFilename {
                    return hex
                }
            } else {
                return hex
            }
        }
        return nil
    }

    nonisolated static func sha256Hex(of fileURL: URL) throws -> String {
        let fh = try FileHandle(forReadingFrom: fileURL)
        defer { try? fh.close() }
        var hasher = SHA256()
        while true {
            let chunk = try fh.read(upToCount: 1024 * 1024) ?? Data()
            if chunk.isEmpty { break }
            hasher.update(data: chunk)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    // MARK: - Download, verify, stage & atomic swap

    struct StagedUpdate: Sendable {
        let stagingRoot: URL
        let appURL: URL
    }

    nonisolated static func checkTargetWritable(_ appURL: URL) -> String? {
        let parent = appURL.deletingLastPathComponent()
        if appURL.path.hasPrefix("/Volumes/") {
            return "Move DriveRelay.app to /Applications before installing updates."
        }
        guard FileManager.default.isWritableFile(atPath: parent.path) else {
            return "Cannot write to \(parent.path). Move DriveRelay.app to a writable Applications folder or update manually."
        }
        return nil
    }

    nonisolated static func teamIdentifier(of appURL: URL) -> String? {
        var code: SecStaticCode?
        guard SecStaticCodeCreateWithPath(appURL as CFURL, [], &code) == errSecSuccess, let code else { return nil }
        var info: CFDictionary?
        guard SecCodeCopySigningInformation(code, SecCSFlags(rawValue: kSecCSSigningInformation), &info) == errSecSuccess,
              let dict = info as? [String: Any],
              let team = dict[kSecCodeInfoTeamIdentifier as String] as? String,
              !team.isEmpty else {
            return nil
        }
        return team
    }

    nonisolated static func downloadAndStage(
        release: UpdateRelease,
        currentApp: URL?,
        onProgress: @escaping @Sendable (Double) -> Void,
        onStage: @escaping @Sendable () -> Void
    ) async throws -> StagedUpdate {
        let fm = FileManager.default
        let stagingRoot = fm.temporaryDirectory.appendingPathComponent("driverelay-update-\(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: stagingRoot, withIntermediateDirectories: true)
        var keepStaging = false
        defer {
            if !keepStaging { try? fm.removeItem(at: stagingRoot) }
        }

        // 1. Download expected SHA-256 file
        let (shaData, shaResp) = try await URLSession.shared.data(from: release.sha256URL)
        guard let http = shaResp as? HTTPURLResponse, (200..<300).contains(http.statusCode),
              let shaText = String(data: shaData, encoding: .utf8),
              let expectedSHA = parseSHA256File(shaText, expectedFilename: release.dmgName) else {
            throw APIError(message: "Release is missing a valid SHA-256 checksum for \(release.dmgName).")
        }

        // 2. Download DMG with progress
        let dmgURL = stagingRoot.appendingPathComponent(release.dmgName)
        try await downloadFile(from: release.dmgURL, to: dmgURL, expectedSize: release.dmgSize, onProgress: onProgress)

        onStage()

        // 3. Verify SHA-256 digest
        let actualSHA = try sha256Hex(of: dmgURL)
        guard actualSHA == expectedSHA else {
            throw APIError(message: "Downloaded DMG failed SHA-256 verification (expected \(expectedSHA.prefix(12))…, got \(actualSHA.prefix(12))…).")
        }

        // 4. Mount DMG read-only and extract DriveRelay.app intact
        let mountDir = stagingRoot.appendingPathComponent("mount", isDirectory: true)
        try fm.createDirectory(at: mountDir, withIntermediateDirectories: true)
        let stagedApp = stagingRoot.appendingPathComponent("DriveRelay.app", isDirectory: true)

        try await Task.detached(priority: .userInitiated) {
            let attach = Ejector.run("/usr/bin/hdiutil", ["attach", dmgURL.path, "-readonly", "-nobrowse", "-mountpoint", mountDir.path])
            guard attach.status == 0 else {
                throw APIError(message: "Could not mount update DMG: \(attach.output.trimmingCharacters(in: .whitespacesAndNewlines))")
            }
            defer { _ = Ejector.run("/usr/bin/hdiutil", ["detach", mountDir.path]) }

            let srcApp = mountDir.appendingPathComponent("DriveRelay.app", isDirectory: true)
            guard FileManager.default.fileExists(atPath: srcApp.path) else {
                throw APIError(message: "Update DMG does not contain DriveRelay.app.")
            }
            let cp = Ejector.run("/usr/bin/ditto", ["--rsrc", "--extattr", srcApp.path, stagedApp.path])
            guard cp.status == 0 else {
                throw APIError(message: "Could not extract update: \(cp.output.trimmingCharacters(in: .whitespacesAndNewlines))")
            }
            try Self.verifyStagedApp(stagedApp, currentApp: currentApp)
        }.value

        try? fm.removeItem(at: dmgURL)
        keepStaging = true
        return StagedUpdate(stagingRoot: stagingRoot, appURL: stagedApp)
    }

    nonisolated static func verifyStagedApp(_ stagedApp: URL, currentApp: URL?) throws {
        guard let bundle = Bundle(url: stagedApp),
              bundle.bundleIdentifier == "app.driverelay.client" else {
            throw APIError(message: "Update bundle identifier does not match app.driverelay.client.")
        }
        let verify = Ejector.run("/usr/bin/codesign", ["--verify", "--deep", "--strict", stagedApp.path])
        guard verify.status == 0 else {
            throw APIError(message: "Update code signature verification failed: \(verify.output.trimmingCharacters(in: .whitespacesAndNewlines))")
        }
        let usbipStatus = UsbipComponent.status(in: stagedApp)
        guard usbipStatus.isUsable else {
            throw APIError(message: "Update USB component failed verification: \(usbipStatus.description)")
        }
        if let currentApp, let currentTeam = teamIdentifier(of: currentApp) {
            guard teamIdentifier(of: stagedApp) == currentTeam else {
                throw APIError(message: "Update signing team does not match the installed app.")
            }
        }
    }

    /// Atomically swaps `stagedApp` into `targetApp` (sync mode for tests when `relaunch == false`,
    /// or via a detached post-exit shell helper when `relaunch == true`).
    nonisolated static func scheduleReplaceAndRelaunch(stagedApp: URL, stagingRoot: URL, targetApp: URL, relaunch: Bool) throws {
        if !relaunch {
            let fm = FileManager.default
            let parent = targetApp.deletingLastPathComponent()
            let tempNew = parent.appendingPathComponent(".DriveRelay-new-\(UUID().uuidString).app", isDirectory: true)
            let backup = parent.appendingPathComponent(".DriveRelay-old-\(UUID().uuidString).app", isDirectory: true)
            let cp = Ejector.run("/usr/bin/ditto", ["--rsrc", "--extattr", stagedApp.path, tempNew.path])
            guard cp.status == 0 else {
                throw APIError(message: "Could not stage update into \(parent.path): \(cp.output)")
            }
            do {
                if fm.fileExists(atPath: targetApp.path) {
                    try fm.moveItem(at: targetApp, to: backup)
                }
                do {
                    try fm.moveItem(at: tempNew, to: targetApp)
                } catch {
                    if fm.fileExists(atPath: backup.path) {
                        try? fm.moveItem(at: backup, to: targetApp)
                    }
                    throw error
                }
                if fm.fileExists(atPath: backup.path) {
                    try? fm.removeItem(at: backup)
                }
                try? fm.removeItem(at: stagingRoot)
            } catch {
                try? fm.removeItem(at: tempNew)
                throw error
            }
            return
        }

        let pid = ProcessInfo.processInfo.processIdentifier
        let script = """
        set -eu
        PID="$1"; STAGED="$2"; TARGET="$3"; ROOT="$4"
        PARENT="$(dirname "$TARGET")"
        TEMP_NEW="$PARENT/.DriveRelay-new-$$.app"
        BACKUP="$PARENT/.DriveRelay-old-$$.app"
        i=0
        while kill -0 "$PID" 2>/dev/null && [ "$i" -lt 150 ]; do
          sleep 0.1
          i=$((i + 1))
        done
        /usr/bin/ditto --rsrc --extattr "$STAGED" "$TEMP_NEW"
        if [ -e "$TARGET" ]; then
          mv "$TARGET" "$BACKUP"
        fi
        if mv "$TEMP_NEW" "$TARGET"; then
          rm -rf "$BACKUP" "$ROOT"
          /usr/bin/open -n "$TARGET"
        else
          [ -e "$BACKUP" ] && mv "$BACKUP" "$TARGET"
          rm -rf "$TEMP_NEW" "$ROOT"
          exit 1
        fi
        """
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/sh")
        p.arguments = ["-c", script, "driverelay-updater", "\(pid)", stagedApp.path, targetApp.path, stagingRoot.path]
        p.standardInput = FileHandle.nullDevice
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        try p.run()
    }

    nonisolated private static func downloadFile(from url: URL, to destination: URL, expectedSize: Int64, onProgress: @escaping @Sendable (Double) -> Void) async throws {
        let delegate = DownloadDelegate(expectedSize: expectedSize, onProgress: onProgress)
        let session = URLSession(configuration: .ephemeral, delegate: delegate, delegateQueue: nil)
        defer { session.finishTasksAndInvalidate() }
        try await delegate.download(url: url, to: destination, session: session)
    }

    private static func notify(_ title: String, _ body: String) {
        guard Bundle.main.bundleURL.pathExtension == "app" else { return }
        let c = UNMutableNotificationContent()
        c.title = title
        c.body = body
        c.sound = .default
        UNUserNotificationCenter.current().add(UNNotificationRequest(identifier: UUID().uuidString, content: c, trigger: nil))
    }
}

private final class DownloadDelegate: NSObject, URLSessionDownloadDelegate, @unchecked Sendable {
    private let expectedSize: Int64
    private let onProgress: @Sendable (Double) -> Void
    private var destination: URL?
    private var continuation: CheckedContinuation<Void, Error>?

    init(expectedSize: Int64, onProgress: @escaping @Sendable (Double) -> Void) {
        self.expectedSize = expectedSize
        self.onProgress = onProgress
    }

    func download(url: URL, to destination: URL, session: URLSession) async throws {
        self.destination = destination
        try await withCheckedThrowingContinuation { (cont: CheckedContinuation<Void, Error>) in
            self.continuation = cont
            var req = URLRequest(url: url, timeoutInterval: 300)
            req.setValue("DriveRelay-Updater", forHTTPHeaderField: "User-Agent")
            session.downloadTask(with: req).resume()
        }
    }

    func urlSession(_ session: URLSession, downloadTask: URLSessionDownloadTask, didWriteData bytesWritten: Int64, totalBytesWritten: Int64, totalBytesExpectedToWrite: Int64) {
        let denom = totalBytesExpectedToWrite > 0 ? totalBytesExpectedToWrite : expectedSize
        if denom > 0 {
            let p = min(1.0, max(0.0, Double(totalBytesWritten) / Double(denom)))
            onProgress(p)
        }
    }

    func urlSession(_ session: URLSession, downloadTask: URLSessionDownloadTask, didFinishDownloadingTo location: URL) {
        if let http = downloadTask.response as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
            finish(.failure(APIError(message: "Update download failed with HTTP \(http.statusCode).")))
            return
        }
        guard let dest = destination else {
            finish(.failure(APIError(message: "Internal updater error: missing destination.")))
            return
        }
        do {
            try? FileManager.default.removeItem(at: dest)
            try FileManager.default.moveItem(at: location, to: dest)
            onProgress(1.0)
            finish(.success(()))
        } catch {
            finish(.failure(error))
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        if let error {
            finish(.failure(error))
        }
    }

    private func finish(_ result: Result<Void, Error>) {
        guard let cont = continuation else { return }
        continuation = nil
        cont.resume(with: result)
    }
}
