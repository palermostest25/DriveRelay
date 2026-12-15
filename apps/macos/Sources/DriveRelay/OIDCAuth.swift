import Foundation
import AppKit
import Network

/// Native macOS OIDC sign-in flow using an ephemeral 127.0.0.1 callback listener (Network.framework)
/// and the user's default browser. Zero embedded WebViews or third-party dependencies.
enum OIDCAuth {
    struct Result: Sendable {
        let token: String
        let username: String
    }

    enum AuthError: LocalizedError {
        case listenerFailed(String)
        case cancelledOrTimedOut
        case invalidCallback

        var errorDescription: String? {
            switch self {
            case .listenerFailed(let m): return "Could not start local sign-in listener: \(m)"
            case .cancelledOrTimedOut: return "SSO sign-in timed out before completing in the browser."
            case .invalidCallback: return "SSO callback did not return a DriveRelay token."
            }
        }
    }

    private final class StateBox: @unchecked Sendable {
        let lock = NSLock()
        var resumed = false
        var listener: NWListener?
    }

    static func signIn(server: URL, providerID: String, timeoutSeconds: TimeInterval = 180) async throws -> Result {
        let listener: NWListener
        do {
            let params = NWParameters.tcp
            params.requiredLocalEndpoint = NWEndpoint.hostPort(host: .ipv4(.loopback), port: .any)
            listener = try NWListener(using: params)
        } catch {
            throw AuthError.listenerFailed(error.localizedDescription)
        }

        let box = StateBox()
        box.listener = listener
        let queue = DispatchQueue(label: "app.driverelay.oidc")

        return try await withCheckedThrowingContinuation { cont in
            func finish(_ outcome: Swift.Result<Result, Error>) {
                box.lock.lock()
                let already = box.resumed
                box.resumed = true
                let ln = box.listener
                box.listener = nil
                box.lock.unlock()
                guard !already else { return }
                ln?.cancel()
                cont.resume(with: outcome)
            }

            listener.stateUpdateHandler = { state in
                switch state {
                case .ready:
                    guard let port = listener.port?.rawValue else {
                        finish(.failure(AuthError.listenerFailed("no ephemeral port assigned")))
                        return
                    }
                    let cb = "http://127.0.0.1:\(port)/cb"
                    var comps = URLComponents(url: server.appendingPathComponent("api/v1/auth/oidc/\(providerID)/start"), resolvingAgainstBaseURL: false)
                    comps?.queryItems = [URLQueryItem(name: "redirect_to", value: cb)]
                    if let url = comps?.url {
                        DispatchQueue.main.async {
                            NSWorkspace.shared.open(url)
                        }
                    } else {
                        finish(.failure(AuthError.invalidCallback))
                    }
                case .failed(let err):
                    finish(.failure(AuthError.listenerFailed(err.localizedDescription)))
                default:
                    break
                }
            }

            listener.newConnectionHandler = { conn in
                conn.start(queue: queue)
                conn.receive(minimumIncompleteLength: 1, maximumLength: 8192) { data, _, _, _ in
                    defer { conn.cancel() }
                    guard let data, let raw = String(data: data, encoding: .utf8),
                          let firstLine = raw.split(separator: "\r\n").first else {
                        return
                    }
                    let parts = firstLine.split(separator: " ")
                    guard parts.count >= 2,
                          let comps = URLComponents(string: "http://127.0.0.1" + String(parts[1])) else {
                        return
                    }
                    let token = comps.queryItems?.first(where: { $0.name == "token" })?.value
                    let username = comps.queryItems?.first(where: { $0.name == "username" })?.value ?? "sso-user"
                    let html = "<!doctype html><html><body style='font-family:-apple-system,sans-serif;text-align:center;padding:60px'><h2>Signed in to DriveRelay</h2><p>You can close this tab and return to DriveRelay.</p></body></html>"
                    let resp = "HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: \(html.utf8.count)\r\nConnection: close\r\n\r\n\(html)"
                    conn.send(content: Data(resp.utf8), completion: .contentProcessed { _ in
                        conn.cancel()
                        if let token, !token.isEmpty {
                            finish(.success(Result(token: token, username: username)))
                        } else {
                            finish(.failure(AuthError.invalidCallback))
                        }
                    })
                }
            }

            listener.start(queue: queue)
            queue.asyncAfter(deadline: .now() + timeoutSeconds) {
                finish(.failure(AuthError.cancelledOrTimedOut))
            }
        }
    }
}
