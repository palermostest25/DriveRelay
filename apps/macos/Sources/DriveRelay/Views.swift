import SwiftUI
import AppKit

// MARK: shared pieces

struct StatusBadge: View {
    let drive: Drive
    var body: some View {
        let (text, color): (String, Color) = {
            if drive.isFenced { return ("Needs recovery", .red) }
            if drive.isLeased { return ("In use", .orange) }
            if drive.needsCheck { return ("Needs check", .orange) }
            return ("Ready", .green)
        }()
        Text(text)
            .font(.caption2.weight(.semibold))
            .padding(.horizontal, 7).padding(.vertical, 2)
            .background(color.opacity(0.18), in: Capsule())
            .foregroundStyle(color)
    }
}

struct DriveRow: View {
    @EnvironmentObject var model: AppModel
    @ObservedObject var connection: ConnectionManager
    let drive: Drive

    private var isMine: Bool {
        switch connection.state {
        case .connecting(let n), .ejecting(let n): return n == drive.name
        case .connected(let n, _, _): return n == drive.name
        default: return false
        }
    }

    var body: some View {
        HStack(alignment: .center, spacing: 10) {
            Image(systemName: "externaldrive.fill").font(.title2).foregroundStyle(.secondary)
            VStack(alignment: .leading, spacing: 2) {
                Text(drive.name).font(.headline)
                Text("\(formatBytes(drive.usedBytes)) of \(formatBytes(drive.capacityBytes)) · \(drive.filesystem.uppercased())")
                    .font(.caption).foregroundStyle(.secondary)
                if drive.isLeased, !isMine, let who = drive.lease.holderClient {
                    Text("Write owner: \(who)").font(.caption2).foregroundStyle(.secondary)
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
            case .connecting: ProgressView().controlSize(.small)
            case .ejecting: ProgressView().controlSize(.small)
            default: Button("Eject") { connection.safeDisconnect() }.buttonStyle(.borderedProminent)
            }
        } else {
            let allowed = drive.canConnect(clientID: ClientID.value)
            Button("Connect") { model.connect(drive) }
                .disabled(!allowed || connection.state.isActive)
                .help(allowed ? "Attach as a USB drive" : "This drive can't be connected right now")
        }
    }
}

struct ConnectionBanner: View {
    @ObservedObject var connection: ConnectionManager
    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            if case .failed(let msg) = connection.state {
                Label(msg, systemImage: "exclamationmark.triangle.fill").foregroundStyle(.red).font(.callout)
                Button("Dismiss") { connection.dismissFailure() }.controlSize(.small)
            }
            if let m = connection.ejectMessage {
                Label(m, systemImage: "hand.raised.fill").foregroundStyle(.orange).font(.callout)
            }
            if case .connected = connection.state {
                Button("Emergency disconnect…", role: .destructive) {
                    let a = NSAlert()
                    a.messageText = "Emergency disconnect?"
                    a.informativeText = "This cuts the USB connection without unmounting. Files may be lost or corrupted, and the drive will be fenced until an administrator recovers and checks it. Use Eject instead unless the drive is stuck."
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
        .frame(width: 400)
    }
}

// MARK: main window

struct MainWindow: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        TabView(selection: $model.selectedTab) {
            DrivesTab().tabItem { Label("Drives", systemImage: "externaldrive") }.tag(Tab.drives)
            ActivityTab(connection: model.connection).tabItem { Label("Activity", systemImage: "list.bullet.rectangle") }.tag(Tab.activity)
            SettingsTab().tabItem { Label("Settings", systemImage: "gearshape") }.tag(Tab.settings)
        }
        .frame(minWidth: 560, minHeight: 420)
        .padding()
    }
}

struct DrivesTab: View {
    @EnvironmentObject var model: AppModel
    var body: some View {
        VStack(alignment: .leading) {
            if !model.isSignedIn {
                ContentUnavailableLikeView(title: "Not signed in", message: "Open Settings and sign in to your DriveRelay server.")
            } else if model.drives.isEmpty {
                ContentUnavailableLikeView(title: "No drives", message: "Ask an administrator to create a drive and share it with you.")
            } else {
                List(model.drives) { d in DriveRow(connection: model.connection, drive: d).environmentObject(model) }
            }
            ConnectionBanner(connection: model.connection)
            if let e = model.lastError { Text(e).font(.caption).foregroundStyle(.red) }
        }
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
    @ObservedObject var connection: ConnectionManager
    var body: some View {
        if connection.activity.isEmpty {
            ContentUnavailableLikeView(title: "No activity yet", message: "Connection events appear here.")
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

struct SettingsTab: View {
    @EnvironmentObject var model: AppModel
    @State private var server = ""
    @State private var user = ""
    @State private var pass = ""
    @State private var busy = false

    var body: some View {
        Form {
            Section("Server") {
                TextField("Address", text: $server, prompt: Text("https://relay.example.com"))
                    .onAppear { server = model.serverText }
                if let u = ServerAddress.normalize(server), ServerAddress.isInsecureRemote(u) {
                    Label("Plain http:// over the internet exposes your sign-in. Use https:// for a remote server.", systemImage: "exclamationmark.triangle")
                        .foregroundStyle(.orange).font(.caption)
                }
                if model.isSignedIn {
                    LabeledContent("Signed in as", value: model.username ?? "")
                    Button("Sign out") { model.signOut() }
                } else {
                    TextField("Username", text: $user)
                    SecureField("Password", text: $pass)
                    Button(busy ? "Signing in…" : "Sign in") {
                        busy = true
                        Task { await model.signIn(server: server, user: user, password: pass); pass = ""; busy = false }
                    }
                    .disabled(busy || server.isEmpty || user.isEmpty || pass.isEmpty)
                }
                if let e = model.lastError { Text(e).font(.caption).foregroundStyle(.red) }
            }
            Section("USB/IP component") {
                LabeledContent("Status", value: model.usbip.description)
                if !model.usbip.isUsable {
                    Text("The USB component is included in DriveRelay. Reinstall DriveRelay from its DMG if this component is missing or damaged.")
                        .font(.caption).foregroundStyle(.secondary)
                    HStack {
                        Button("Re-check") { Task { await model.refresh() } }
                    }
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
