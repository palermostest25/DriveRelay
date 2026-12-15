import SwiftUI
import AppKit

// MARK: shared pieces

struct StatusBadge: View {
    let drive: Drive
    var body: some View {
        let (text, color): (String, Color) = {
            if drive.takeover != nil { return ("Handing over", .orange) }
            if drive.isLeased {
                if drive.live?.readOnly == true { return ("Read-only", .blue) }
                return ("In use", .orange)
            }
            if drive.isFenced { return ("Repairs on connect", .orange) }
            if drive.needsCheck { return ("Checks on connect", .yellow) }
            return ("Ready", .green)
        }()
        Text(text)
            .font(.caption2.weight(.semibold))
            .padding(.horizontal, 7).padding(.vertical, 2)
            .background(color.opacity(0.18), in: Capsule())
            .foregroundStyle(color)
            .help(drive.isFenced || drive.needsCheck
                  ? "It wasn't ejected cleanly last time. DriveRelay checks and repairs it automatically when you connect."
                  : "")
    }
}

struct DriveRow: View {
    @EnvironmentObject var model: AppModel
    @ObservedObject var connection: ConnectionManager
    let drive: Drive

    private var isMine: Bool {
        switch connection.state {
        case .connecting(let n), .ejecting(let n): return n == drive.name
        case .connected(let n, _, _, _): return n == drive.name
        default: return false
        }
    }

    private var syncSubtitle: String? {
        guard drive.syncPolicy?.enabled == true else { return nil }
        guard let j = drive.lastSync else { return "Cloud backup configured" }
        switch j.state {
        case "running", "queued": return "Cloud sync in progress…"
        case "failed": return "Cloud sync failed"
        default: return "Cloud synced"
        }
    }

    private var holderLine: String {
        guard let h = drive.holder else { return "In use on another computer" }
        var line = "In use by \(h.label)"
        if let ms = h.sinceMs, ms > 0 {
            let f = RelativeDateTimeFormatter()
            f.unitsStyle = .short
            line += " · \(f.localizedString(for: Date(timeIntervalSince1970: Double(ms) / 1000), relativeTo: Date()))"
        }
        return line
    }

    var body: some View {
        HStack(alignment: .center, spacing: 10) {
            Image(systemName: "externaldrive.fill").font(.title2).foregroundStyle(.secondary)
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Text(drive.name).font(.headline)
                    if drive.writeThrough == true {
                        Text("WT")
                            .font(.caption2.weight(.semibold))
                            .padding(.horizontal, 5).padding(.vertical, 1)
                            .background(Color.secondary.opacity(0.18), in: Capsule())
                            .help("Write-Through durability (SCSI WCE=0)")
                    }
                }
                Text("\(formatBytes(drive.usedBytes)) of \(formatBytes(drive.capacityBytes)) · \(drive.filesystem.uppercased()) · \(drive.schemeLabel)")
                    .font(.caption).foregroundStyle(.secondary)
                if drive.isLeased, !isMine {
                    Text(holderLine).font(.caption2).foregroundStyle(.secondary)
                } else if let sync = syncSubtitle {
                    Text(sync).font(.caption2).foregroundStyle(.secondary)
                }
            }
            Spacer()
            StatusBadge(drive: drive)
            action
        }
        .padding(.vertical, 4)
    }

    @ViewBuilder private var action: some View {
        if isMine {
            switch connection.state {
            case .connecting, .ejecting:
                ProgressView().controlSize(.small)
            default:
                Menu {
                    Button("Eject") { connection.safeDisconnect() }
                    Button("Check & Repair Now") { model.checkAndRepair() }
                        .disabled(connection.isRepairing)
                } label: {
                    Text("Eject")
                } primaryAction: {
                    connection.safeDisconnect()
                }
                .fixedSize()
                .help("Eject safely (click the arrow to check & repair the drive)")
            }
        } else {
            let canRW = drive.canConnect(clientID: ClientID.value, readOnly: false)
            let canRO = drive.canConnect(clientID: ClientID.value, readOnly: true)
            if canRW {
                Menu {
                    Button("Connect (Read / Write)") { model.connect(drive, readOnly: false) }
                    Button("Connect Read-Only (Write-Protected)") { model.connect(drive, readOnly: true) }
                    if model.isAdmin, drive.syncPolicy?.enabled == true {
                        Divider()
                        Button("Sync to Cloud Now") { Task { await model.triggerSync(drive) } }
                    }
                } label: {
                    Text("Connect")
                } primaryAction: {
                    model.connect(drive, readOnly: false)
                }
                .disabled(connection.state.isActive)
                .help("Attach as a USB flash drive (click arrow for Read-Only)")
            } else if canRO {
                Button("Connect RO") { model.connect(drive, readOnly: true) }
                    .disabled(connection.state.isActive)
                    .help("Attach as a hardware write-protected USB flash drive")
            } else if drive.heldByOther(clientID: ClientID.value) {
                Button("Take Over…") { confirmTakeOver() }
                    .disabled(connection.state.isActive || model.takeover != nil)
                    .help("Ask \(drive.holder?.label ?? "the other computer") to hand this drive over")
            } else {
                Button("Connect") {}
                    .disabled(true)
                    .help("This drive can't be connected right now")
            }
        }
    }
}

extension DriveRow {
    func confirmTakeOver() {
        let who = drive.holder?.label ?? "another computer"
        let a = NSAlert()
        a.messageText = "Take over \(drive.name)?"
        a.informativeText = "It's in use by \(who). Their Mac ejects it safely and hands it over, or they can say they still need it. If nobody answers within 30 seconds, it's handed over anyway."
        a.addButton(withTitle: "Take Over")
        a.addButton(withTitle: "Cancel")
        if a.runModal() == .alertFirstButtonReturn { model.takeOver(drive) }
    }
}

struct ConnectionBanner: View {
    @EnvironmentObject var model: AppModel
    @ObservedObject var connection: ConnectionManager
    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            if let n = connection.networkBanner {
                HStack(alignment: .top, spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text(n).font(.callout).foregroundStyle(.orange)
                }
                if connection.isReconnecting {
                    Button("Stop reconnecting") { connection.cancelReconnect() }.controlSize(.small)
                }
            }
            if let h = connection.handover {
                VStack(alignment: .leading, spacing: 4) {
                    Label("\(h.who) wants \(connection.state.driveName ?? "this drive")\(h.force ? " now" : "")", systemImage: "person.2.fill")
                        .font(.callout.weight(.semibold)).foregroundStyle(.orange)
                    if let busy = h.busyMessage {
                        Text("It's still in use (\(busy)). Save your work, then hand it over. It's handed over automatically in \(Text(h.deadline, style: .relative)).")
                            .font(.caption)
                        HStack {
                            Button("Hand Over Now") { connection.handOverNow() }.buttonStyle(.borderedProminent)
                            if !h.force { Button("Keep Using") { connection.keepUsing() } }
                        }
                        .controlSize(.small)
                    } else {
                        Text("Ejecting and handing it over…").font(.caption)
                    }
                }
            }
            if let t = model.takeover {
                VStack(alignment: .leading, spacing: 4) {
                    switch t.state {
                    case "declined":
                        Label("\(t.holder) is still using \(t.driveName)", systemImage: "hand.raised.fill")
                            .font(.callout).foregroundStyle(.orange)
                        if let m = t.message { Text("“\(m)”").font(.caption) }
                        HStack {
                            Button("Take Over Anyway") { model.takeOverAnyway() }
                            Button("OK") { model.cancelTakeover() }
                        }.controlSize(.small)
                    case "failed":
                        Label(t.message ?? "Couldn't take over \(t.driveName).", systemImage: "exclamationmark.triangle.fill")
                            .font(.callout).foregroundStyle(.red)
                        Button("OK") { model.cancelTakeover() }.controlSize(.small)
                    default:
                        HStack(spacing: 8) {
                            ProgressView().controlSize(.small)
                            Text(t.message ?? "Asking \(t.holder) to hand over \(t.driveName)…\(t.remaining.map { " (up to \($0)s)" } ?? "")")
                                .font(.callout)
                        }
                        Button("Cancel") { model.cancelTakeover() }.controlSize(.small)
                    }
                }
            }
            if let r = connection.repairStatus {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text(r).font(.callout)
                }
            }
            if let p = connection.problem {
                VStack(alignment: .leading, spacing: 4) {
                    Label(p.title, systemImage: p.offerErase ? "exclamationmark.triangle.fill" : "wrench.and.screwdriver.fill")
                        .font(.callout.weight(.semibold)).foregroundStyle(p.offerErase ? .red : .orange)
                    Text(p.message).font(.caption).fixedSize(horizontal: false, vertical: true)
                    HStack {
                        if p.offerCheck, connection.state.connectedDriveName == p.driveName {
                            Button("Check Again") { connection.checkAndRepair() }.disabled(connection.isRepairing)
                        }
                        if p.offerErase, let d = model.drives.first(where: { $0.id == p.driveID }) {
                            Button("Erase Drive…", role: .destructive) { Task { await model.eraseDrive(d) } }
                        }
                        Button("Dismiss") { connection.problem = nil }
                    }.controlSize(.small)
                }
            }
            if case .failed(let msg) = connection.state {
                Label(msg, systemImage: "exclamationmark.triangle.fill").foregroundStyle(.red).font(.callout)
                Button("Dismiss") { connection.dismissFailure() }.controlSize(.small)
            }
            if let m = connection.ejectMessage {
                Label(m, systemImage: "hand.raised.fill").foregroundStyle(.orange).font(.callout)
            }
            if case .connected(_, _, _, let ro) = connection.state {
                HStack(spacing: 10) {
                    if ro {
                        Label("Hardware write-protected (read-only)", systemImage: "lock.fill")
                            .font(.caption).foregroundStyle(.blue)
                    }
                    Button("Emergency disconnect…", role: .destructive) {
                        let a = NSAlert()
                        a.messageText = "Emergency disconnect?"
                        a.informativeText = "This cuts the USB connection without unmounting. Files being written may be lost. The drive is checked and repaired automatically the next time it connects. Use Eject instead unless the drive is stuck."
                        a.alertStyle = .critical
                        a.addButton(withTitle: "Cut connection")
                        a.addButton(withTitle: "Cancel")
                        if a.runModal() == .alertFirstButtonReturn { connection.emergencyDisconnect() }
                    }
                    .controlSize(.small)
                }
            }
        }
    }
}

// MARK: menu bar

struct MenuView: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.openWindow) private var openWindow

    private func open(_ tab: Tab) {
        model.selectedTab = tab
        openWindow(id: "main")
        NSApp.activate(ignoringOtherApps: true)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Text("DriveRelay").font(.headline)
                Spacer()
                Circle().fill(model.serverReachable ? Color.green : Color.red).frame(width: 8, height: 8)
                Text(model.serverReachable ? "Server online" : "Server unreachable").font(.caption).foregroundStyle(.secondary)
            }
            if !model.isSignedIn {
                Text("Sign in to see your drives.").foregroundStyle(.secondary)
                Button("Sign in…") { open(.settings) }
            } else if model.drives.isEmpty {
                Text("No drives available.").foregroundStyle(.secondary)
            } else {
                ForEach(model.drives) { d in
                    DriveRow(connection: model.connection, drive: d).environmentObject(model)
                }
            }
            ConnectionBanner(connection: model.connection)
            UpdateBanner(updater: model.updater, driveActive: model.connection.state.isActive)
            Divider()
            HStack {
                Button("Open DriveRelay") { open(.drives) }
                Button("Replicate…") { open(.replicate) }
                Button("Settings…") { open(.settings) }
                Spacer()
                Button("Quit") {
                    if model.connection.state.isActive {
                        let a = NSAlert()
                        a.messageText = "A drive is still connected"
                        a.informativeText = "Eject it first, otherwise it will be cut off uncleanly."
                        a.runModal()
                    } else { NSApp.terminate(nil) }
                }
            }
            .controlSize(.small)
        }
        .padding(14)
        .frame(width: 420)
    }
}

// MARK: main window

struct MainWindow: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        TabView(selection: $model.selectedTab) {
            DrivesTab().tabItem { Label("Drives", systemImage: "externaldrive") }.tag(Tab.drives)
            ReplicateTab().tabItem { Label("Replicate", systemImage: "arrow.left.arrow.right.circle") }.tag(Tab.replicate)
            ActivityTab(connection: model.connection).tabItem { Label("Activity", systemImage: "list.bullet.rectangle") }.tag(Tab.activity)
            SettingsTab().tabItem { Label("Settings", systemImage: "gearshape") }.tag(Tab.settings)
        }
        .frame(minWidth: 620, minHeight: 480)
        .padding()
    }
}

struct DrivesTab: View {
    @EnvironmentObject var model: AppModel
    @State private var showCreate = false

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if model.isSignedIn {
                HStack {
                    Text("Virtual USB Drives").font(.title3.weight(.semibold))
                    Spacer()
                    if model.isAdmin {
                        Button { showCreate = true } label: { Label("New Drive", systemImage: "plus") }
                    }
                    Button { Task { await model.refresh() } } label: { Image(systemName: "arrow.clockwise") }
                        .help("Refresh drive list")
                }
            }
            if !model.isSignedIn {
                ContentUnavailableLikeView(title: "Not signed in", message: "Open Settings and sign in to your DriveRelay server.")
            } else if model.drives.isEmpty {
                ContentUnavailableLikeView(title: "No drives", message: model.isAdmin ? "Click New Drive to create your first virtual USB drive." : "Ask an administrator to create a drive and share it with you.")
            } else {
                List(model.drives) { d in DriveRow(connection: model.connection, drive: d).environmentObject(model) }
            }
            ConnectionBanner(connection: model.connection)
            if let notice = model.statusNotice { Text(notice).font(.caption).foregroundStyle(.green) }
            if let e = model.lastError { Text(e).font(.caption).foregroundStyle(.red) }
        }
        .sheet(isPresented: $showCreate) {
            CreateDriveSheet(isPresented: $showCreate).environmentObject(model)
        }
    }
}

struct CreateDriveSheet: View {
    @EnvironmentObject var model: AppModel
    @Binding var isPresented: Bool
    @State private var name = ""
    @State private var filesystem = "fat32"
    @State private var scheme = "mbr"
    @State private var capacityGiB: Int64 = 64
    @State private var label = ""
    @State private var profile = "dj"
    @State private var writeThrough = false
    @State private var busy = false
    @State private var err: String?

    private var sizes: [Int64] {
        (scheme == "gpt" && filesystem != "fat32")
            ? [8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192]
            : [8, 16, 32, 64, 128, 256, 512, 1024]
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("New Virtual USB Drive").font(.title3.weight(.semibold))
            Form {
                TextField("Name", text: $name, prompt: Text("Main DJ USB"))
                Picker("Filesystem", selection: $filesystem) {
                    Text("FAT32 (rekordbox & CDJs)").tag("fat32")
                    Text("exFAT (>4 GiB files, up to 16 TiB)").tag("exfat")
                    Text("Raw (format in Disk Utility)").tag("raw")
                }
                Picker("Partition table", selection: $scheme) {
                    Text("MBR (universal DJ compatibility)").tag("mbr")
                    Text("GPT (modern, >2 TiB support)").tag("gpt")
                    if filesystem == "raw" {
                        Text("None (unpartitioned)").tag("none")
                    }
                }
                Picker("Capacity (sparse)", selection: $capacityGiB) {
                    ForEach(sizes, id: \.self) { g in
                        Text(g >= 1024 ? "\(g / 1024) TiB" : "\(g) GiB").tag(g)
                    }
                }
                TextField("Volume label (optional)", text: $label)
                Picker("Profile", selection: $profile) {
                    Text("DJ (rekordbox)").tag("dj")
                    Text("Generic").tag("generic")
                }
                Toggle("Write-Through durability (SCSI WCE=0)", isOn: $writeThrough)
            }
            .formStyle(.grouped)
            if let err { Text(err).font(.caption).foregroundStyle(.red) }
            HStack {
                Spacer()
                Button("Cancel") { isPresented = false }
                Button(busy ? "Creating…" : "Create") {
                    busy = true
                    err = nil
                    Task {
                        do {
                            try await model.createDrive(
                                name: name,
                                capacityBytes: capacityGiB * (1 << 30),
                                filesystem: filesystem,
                                partitionScheme: scheme,
                                label: label,
                                profile: profile,
                                writeThrough: writeThrough
                            )
                            isPresented = false
                        } catch {
                            err = error.localizedDescription
                        }
                        busy = false
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(busy || name.trimmingCharacters(in: .whitespaces).isEmpty)
            }
        }
        .padding(20)
        .frame(width: 440)
    }
}

// MARK: physical USB replicator

struct ReplicateTab: View {
    @EnvironmentObject var model: AppModel
    @State private var selectedPhysicalID: String = ""
    @State private var direction: Int = 0 // 0 = Virtual -> Physical, 1 = Physical -> Virtual
    @State private var verifyChecksums = true
    @State private var deleteExtra = false

    private var selectedPhysical: ExternalVolume? {
        model.physicalVolumes.first { $0.id == selectedPhysicalID } ?? model.physicalVolumes.first
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack {
                Text("Physical USB Replication").font(.title3.weight(.semibold))
                Spacer()
                Button { model.refreshVolumes() } label: { Label("Scan USB Drives", systemImage: "arrow.clockwise") }
                    .disabled(model.replicationRunning)
            }
            Text("Transfer your completed virtual USB export (including PIONEER/ metadata and hidden files) onto a real physical USB stick incrementally, or import a physical stick into DriveRelay. Internal system disks are strictly excluded.")
                .font(.caption).foregroundStyle(.secondary)

            Form {
                Section("Connected Virtual Drive") {
                    if let virt = model.mountedVirtual {
                        LabeledContent("Volume", value: "\(virt.name) (\(virt.filesystem.uppercased()), \(formatBytes(virt.totalBytes)))")
                        LabeledContent("Mount", value: virt.mountPath.path)
                    } else {
                        Text("Connect a DriveRelay virtual drive in the Drives tab first.")
                            .foregroundStyle(.secondary)
                    }
                }
                Section("Physical External USB Stick") {
                    if model.physicalVolumes.isEmpty {
                        Text("No writable external physical USB sticks detected. Plug in a USB stick and click Scan USB Drives.")
                            .foregroundStyle(.secondary)
                    } else {
                        Picker("Target USB stick", selection: $selectedPhysicalID) {
                            ForEach(model.physicalVolumes) { v in
                                Text("\(v.name) — \(formatBytes(v.freeBytes)) free of \(formatBytes(v.totalBytes)) (\(v.filesystem.uppercased()), \(v.bsdWholeDisk))").tag(v.id)
                            }
                        }
                        .onAppear {
                            if selectedPhysicalID.isEmpty, let first = model.physicalVolumes.first {
                                selectedPhysicalID = first.id
                            }
                        }
                    }
                }
                Section("Options") {
                    Picker("Direction", selection: $direction) {
                        Text("Virtual Drive → Physical USB Stick").tag(0)
                        Text("Physical USB Stick → Virtual Drive").tag(1)
                    }
                    Toggle("Verify SHA-256 checksums after copying", isOn: $verifyChecksums)
                    Toggle("Mirror exactly (delete extra files on destination)", isOn: $deleteExtra)
                }
            }
            .formStyle(.grouped)

            if let prog = model.replicationProgress, model.replicationRunning {
                VStack(alignment: .leading, spacing: 4) {
                    HStack {
                        Text("Syncing \(prog.filesDone)/\(prog.filesTotal) files — \(formatBytes(prog.bytesCopied)) / \(formatBytes(prog.bytesTotal))")
                            .font(.caption)
                        Spacer()
                        Button("Cancel") { model.cancelReplication() }.controlSize(.small)
                    }
                    ProgressView(value: prog.bytesTotal > 0 ? Double(prog.bytesCopied) / Double(prog.bytesTotal) : 0)
                    Text(prog.currentFile).font(.caption2).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                }
            }

            if let sum = model.replicationSummary {
                Label("Done: \(sum.filesCopied) copied, \(sum.filesSkipped) unchanged, \(sum.filesDeleted) removed (\(formatBytes(sum.bytesCopied))).", systemImage: "checkmark.circle.fill")
                    .foregroundStyle(.green).font(.callout)
            }
            if let err = model.replicationError {
                Label(err, systemImage: "exclamationmark.triangle.fill").foregroundStyle(.red).font(.callout)
            }

            HStack {
                Button("Start Replication") {
                    guard let virt = model.mountedVirtual, let phys = selectedPhysical else { return }
                    let src = direction == 0 ? virt.mountPath : phys.mountPath
                    let dst = direction == 0 ? phys.mountPath : virt.mountPath
                    let dstName = direction == 0 ? phys.name : virt.name
                    if deleteExtra {
                        let a = NSAlert()
                        a.messageText = "Mirror and delete extra files on \(dstName)?"
                        a.informativeText = "Files on \(dstName) that do not exist in the source will be permanently deleted."
                        a.alertStyle = .warning
                        a.addButton(withTitle: "Mirror")
                        a.addButton(withTitle: "Cancel")
                        if a.runModal() != .alertFirstButtonReturn { return }
                    }
                    model.startReplication(source: src, destination: dst, deleteExtra: deleteExtra, verifyChecksums: verifyChecksums)
                }
                .buttonStyle(.borderedProminent)
                .disabled(model.replicationRunning || model.mountedVirtual == nil || selectedPhysical == nil)

                if let phys = selectedPhysical {
                    Button("Safe Eject \(phys.name)") { model.ejectPhysicalVolume(phys) }
                        .disabled(model.replicationRunning)
                }
            }
        }
        .onAppear { model.refreshVolumes() }
    }
}

struct ContentUnavailableLikeView: View {
    let title: String
    let message: String
    var body: some View {
        VStack(spacing: 6) {
            Text(title).font(.title3.weight(.semibold))
            Text(message).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}

struct ActivityTab: View {
    @EnvironmentObject var model: AppModel
    @ObservedObject var connection: ConnectionManager
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if let d = model.connectedDrive, let live = d.live {
                HStack(spacing: 16) {
                    Label("Read: \(formatUIntBytes(live.readBytes))", systemImage: "arrow.down.circle")
                    Label("Written: \(formatUIntBytes(live.writeBytes))", systemImage: "arrow.up.circle")
                    Label("SCSI cmds: \(live.scsiCommands ?? 0)", systemImage: "cpu")
                    if let errs = live.scsiErrors, errs > 0 {
                        Label("Errors: \(errs)", systemImage: "exclamationmark.triangle").foregroundStyle(.red)
                    }
                }
                .font(.caption.monospacedDigit())
                .padding(8)
                .background(Color.secondary.opacity(0.1), in: RoundedRectangle(cornerRadius: 8))
            }
            if connection.activity.isEmpty {
                ContentUnavailableLikeView(title: "No activity yet", message: "Connection and replication events appear here.")
            } else {
                List(connection.activity) { line in
                    HStack(alignment: .firstTextBaseline) {
                        Text(line.date, style: .time).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                        Text(line.text).foregroundStyle(line.isError ? Color.red : Color.primary)
                    }
                }
            }
        }
    }
}

struct SettingsTab: View {
    @EnvironmentObject var model: AppModel
    @State private var server = ""
    @State private var user = ""
    @State private var pass = ""
    @State private var busy = false

    var body: some View {
        Form {
            Section("Server") {
                HStack {
                    TextField("Address", text: $server, prompt: Text("https://relay.example.com"))
                        .onAppear {
                            server = model.serverText
                            if !server.isEmpty { Task { await model.fetchOIDCProviders(for: server) } }
                        }
                        .onSubmit { Task { await model.fetchOIDCProviders(for: server) } }
                    if !model.isSignedIn {
                        Button("Check SSO") { Task { await model.fetchOIDCProviders(for: server) } }
                            .controlSize(.small)
                            .disabled(server.isEmpty)
                    }
                }
                if let u = ServerAddress.normalize(server), ServerAddress.isInsecureRemote(u) {
                    Label("Plain http:// over the internet exposes your sign-in. Use https:// for a remote server.", systemImage: "exclamationmark.triangle")
                        .foregroundStyle(.orange).font(.caption)
                }
                if model.isSignedIn {
                    LabeledContent("Signed in as", value: "\(model.username ?? "") (\(model.userRole))")
                    HStack {
                        Button("Sign out") { model.signOut() }
                        if model.isAdmin {
                            Button("Export Server Diagnostics…") { Task { await model.exportDiagnostics() } }
                        }
                    }
                } else {
                    TextField("Username", text: $user)
                    SecureField("Password", text: $pass)
                    Button(busy ? "Signing in…" : "Sign in") {
                        busy = true
                        Task { await model.signIn(server: server, user: user, password: pass); pass = ""; busy = false }
                    }
                    .disabled(busy || server.isEmpty || user.isEmpty || pass.isEmpty)

                    if !model.oidcProviders.isEmpty {
                        Divider()
                        ForEach(model.oidcProviders) { prov in
                            Button("Sign in with \(prov.name)") {
                                busy = true
                                Task { await model.signInWithOIDC(server: server, provider: prov); busy = false }
                            }
                            .disabled(busy)
                        }
                    }
                }
                if let e = model.lastError { Text(e).font(.caption).foregroundStyle(.red) }
            }
            Section("USB/IP component") {
                LabeledContent("Status", value: model.usbip.description)
                if !model.usbip.isUsable {
                    Text("The USB component is included in DriveRelay. Reinstall DriveRelay from its DMG if this component is missing or damaged.")
                        .font(.caption).foregroundStyle(.secondary)
                    Button("Re-check") { Task { await model.refresh() } }
                }
            }
            Section("Updates") {
                Toggle("Check for updates automatically", isOn: Binding(get: { model.updater.autoCheck }, set: { model.updater.autoCheck = $0 }))
                Toggle("Install updates automatically when idle", isOn: Binding(get: { model.updater.autoInstall }, set: { model.updater.autoInstall = $0 }))
                    .disabled(!model.updater.autoCheck)
                Toggle("Include prerelease versions", isOn: Binding(get: { model.updater.includePrereleases }, set: { model.updater.includePrereleases = $0 }))
                UpdateControlsView(updater: model.updater, driveActive: model.connection.state.isActive)
                LabeledContent("Version", value: Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev")
            }
            Section("General") {
                Toggle("Launch at login", isOn: Binding(get: { model.launchAtLogin }, set: { model.setLaunchAtLogin($0) }))
                if model.isSignedIn && !model.drives.isEmpty {
                    Picker("Auto-connect on launch", selection: $model.autoConnectDriveID) {
                        Text("None").tag("")
                        ForEach(model.drives) { d in
                            Text(d.name).tag(d.id)
                        }
                    }
                }
                LabeledContent("This Mac's client id", value: ClientID.value)
            }
        }
        .formStyle(.grouped)
    }
}

struct UpdateBanner: View {
    @ObservedObject var updater: Updater
    let driveActive: Bool

    var body: some View {
        switch updater.state {
        case .available(let rel):
            HStack(spacing: 8) {
                Label("Update \(rel.tag) available", systemImage: "arrow.down.circle.fill")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.blue)
                Spacer()
                Button("Install") { Task { await updater.downloadAndInstall(rel) } }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.small)
                    .disabled(driveActive)
                    .help(driveActive ? "Eject the connected drive before installing an update" : "Download, verify and relaunch DriveRelay \(rel.tag)")
            }
            .padding(8)
            .background(Color.blue.opacity(0.1), in: RoundedRectangle(cornerRadius: 8))
        case .downloading(let rel, let p):
            VStack(alignment: .leading, spacing: 4) {
                Text("Downloading \(rel.tag)… \(Int(p * 100))%").font(.caption)
                ProgressView(value: p)
            }
        case .verifying(let rel):
            HStack(spacing: 6) {
                ProgressView().controlSize(.small)
                Text("Verifying \(rel.tag) signature & checksum…").font(.caption)
            }
        case .installing(let rel):
            HStack(spacing: 6) {
                ProgressView().controlSize(.small)
                Text("Installing \(rel.tag) and relaunching…").font(.caption)
            }
        default:
            EmptyView()
        }
    }
}

struct UpdateControlsView: View {
    @ObservedObject var updater: Updater
    let driveActive: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            switch updater.state {
            case .idle:
                Button("Check for updates") { Task { await updater.check(background: false) } }
            case .checking:
                HStack(spacing: 6) { ProgressView().controlSize(.small); Text("Checking for updates…").font(.caption) }
            case .upToDate(let current):
                HStack {
                    Text("You're up to date (\(current)).").font(.caption).foregroundStyle(.secondary)
                    Spacer()
                    Button("Check again") { Task { await updater.check(background: false) } }.controlSize(.small)
                }
            case .available(let rel):
                Text("Version \(rel.tag) is available (\(formatBytes(rel.dmgSize))).").font(.callout.weight(.medium))
                if driveActive {
                    Text("Eject your connected virtual drive before installing.").font(.caption).foregroundStyle(.orange)
                }
                HStack {
                    Button("Download & Install") { Task { await updater.downloadAndInstall(rel) } }
                        .buttonStyle(.borderedProminent)
                        .disabled(driveActive)
                    Button("Release notes") { NSWorkspace.shared.open(rel.htmlURL) }
                }
            case .downloading(let rel, let p):
                Text("Downloading \(rel.tag)… \(Int(p * 100))%").font(.caption)
                ProgressView(value: p)
            case .verifying(let rel):
                HStack(spacing: 6) { ProgressView().controlSize(.small); Text("Verifying SHA-256 and signature for \(rel.tag)…").font(.caption) }
            case .installing(let rel):
                HStack(spacing: 6) { ProgressView().controlSize(.small); Text("Installing \(rel.tag) and relaunching…").font(.caption) }
            case .failed(let msg):
                Text(msg).font(.caption).foregroundStyle(.red)
                Button("Try again") { Task { await updater.check(background: false) } }.controlSize(.small)
            }
        }
    }
}
