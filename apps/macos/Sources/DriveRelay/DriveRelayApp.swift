import SwiftUI
import UserNotifications

@main
struct DriveRelayApp: App {
    @StateObject private var model = AppModel()

    init() {
        if Bundle.main.bundleURL.pathExtension == "app" {
            UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound]) { _, _ in }
        }
    }

    var body: some Scene {
        MenuBarExtra {
            MenuView().environmentObject(model)
        } label: {
            Image(systemName: model.connection.symbolName)
        }
        .menuBarExtraStyle(.window)

        Window("DriveRelay", id: "main") {
            MainWindow().environmentObject(model)
        }
    }
}
