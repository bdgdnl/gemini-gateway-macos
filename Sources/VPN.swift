import Foundation

struct TailscaleVPN {
    let controller: URL
    var installed: Bool { FileManager.default.isReadableFile(atPath: controller.path) }

    private func run(_ command: String) throws -> String {
        guard installed else {
            throw GatewayError("Для Tailscale нужен локальный скрипт ~/Library/Application Support/Gemini Gateway/Tailscale/control.py.")
        }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
        process.arguments = [controller.path, command]
        process.standardInput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice
        let output = Pipe()
        process.standardOutput = output
        do { try process.run() }
        catch { throw GatewayError("Не удалось запустить управление Tailscale. Проверьте установку Python 3.") }
        let timeout = DispatchWorkItem { if process.isRunning { process.terminate() } }
        DispatchQueue.global().asyncAfter(deadline: .now() + (command == "on" ? 60 : 15), execute: timeout)
        defer { timeout.cancel() }
        let data = output.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        guard process.terminationStatus == 0 else {
            throw GatewayError("Не удалось выполнить ts \(command). Проверьте подключение командой ts status в Терминале.")
        }
        return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    func route() throws -> ProxyRoute {
        let address = try run("addr")
        guard let route = try? ProxyRoute(address), let port = route.url?.port,
              address == "socks5://127.0.0.1:\(port)" else {
            throw GatewayError("Команда ts addr должна вернуть локальный адрес SOCKS5 на 127.0.0.1.")
        }
        return route
    }

    func connect() throws { _ = try run("on") }
    func disconnect() throws { _ = try run("off") }
}

enum AmneziaVPN {
    struct Profile {
        let id: String
        let name: String
        let state: String
        let enabled: Bool
    }

    private static let profilePattern = try! NSRegularExpression(
        pattern: #"^[ \t]*(\*)?[ \t]*\(([^\r\n)]+)\)[ \t]+([0-9A-Fa-f-]{36})[ \t]+VPN[ \t]+\(org\.amnezia\.awg\)(?:[ \t]+"(.*)")?"#,
        options: .anchorsMatchLines
    )

    private static func command(_ arguments: [String]) throws -> String {
        let p = Process(); p.executableURL = URL(fileURLWithPath: "/usr/sbin/scutil"); p.arguments = arguments
        let output = Pipe(); p.standardOutput = output; p.standardError = FileHandle.nullDevice
        try p.run(); let data = output.fileHandleForReading.readDataToEndOfFile(); p.waitUntilExit()
        guard p.terminationStatus == 0 else { throw GatewayError("macOS не смогла проверить подключение AmneziaWG.") }
        return String(decoding: data, as: UTF8.self)
    }
    static func profiles(in list: String) -> [Profile] {
        profilePattern.matches(in: list, range: NSRange(list.startIndex..., in: list)).compactMap { match in
            guard let stateRange = Range(match.range(at: 2), in: list),
                  let idRange = Range(match.range(at: 3), in: list),
                  let id = UUID(uuidString: String(list[idRange])) else { return nil }
            let name = Range(match.range(at: 4), in: list).map { String(list[$0]) } ?? ""
            return Profile(id: id.uuidString, name: name,
                           state: String(list[stateRange]), enabled: match.range(at: 1).location != NSNotFound)
        }
    }
    static func connectedService(in list: String) -> String? {
        profiles(in: list).first { $0.state == "Connected" }?.id
    }
    static func connectionProfiles() throws -> [Profile] {
        let saved = profiles(in: try command(["--nc", "list"]))
        if let active = saved.first(where: { $0.state == "Connected" })
            ?? saved.first(where: { $0.state == "Connecting" }) {
            return [active]
        }
        guard !saved.isEmpty else { throw GatewayError("Добавьте свой профиль в AmneziaWG, затем подключите его из Gateway.") }
        let enabled = saved.filter(\.enabled)
        guard !enabled.isEmpty else { throw GatewayError("Включите профиль AmneziaWG в настройках VPN macOS.") }
        return enabled
    }
    static func connect(_ profile: Profile, timeout: TimeInterval = 15,
                        run: ([String]) throws -> String = command) throws -> String {
        let statusCommand = ["--nc", "status", profile.id]
        let status = try run(statusCommand)
        if let interface = tunnelInterface(in: status) { return interface }

        switch status.components(separatedBy: .newlines).first {
        case "Disconnected":
            do { _ = try run(["--nc", "start", profile.id]) }
            catch { throw GatewayError("macOS не удалось запустить профиль AmneziaWG. Проверьте настройки VPN.") }
        case "Connected", "Connecting":
            break
        default:
            throw GatewayError("Профиль AmneziaWG сейчас недоступен для подключения. Проверьте настройки VPN macOS.")
        }

        guard let interface = try waitForStatus(timeout: timeout, read: { try run(statusCommand) }, result: tunnelInterface(in:)) else {
            throw GatewayError("Туннель AmneziaWG не поднялся. Проверьте профиль VPN и подключение Happ.")
        }
        return interface
    }
    static func disconnect(timeout: TimeInterval = 15, run: ([String]) throws -> String = command) throws -> Bool {
        let saved = profiles(in: try run(["--nc", "list"]))
        guard let profile = saved.first(where: { $0.state == "Connected" })
            ?? saved.first(where: { $0.state == "Connecting" || $0.state == "Disconnecting" }) else { return false }

        let statusCommand = ["--nc", "status", profile.id]
        switch try run(statusCommand).components(separatedBy: .newlines).first {
        case "Connected", "Connecting":
            do { _ = try run(["--nc", "stop", profile.id]) }
            catch { throw GatewayError("macOS не удалось отключить профиль AmneziaWG. Проверьте настройки VPN.") }
        case "Disconnected":
            return false
        case "Disconnecting":
            break
        default:
            throw GatewayError("Не удалось определить состояние туннеля AmneziaWG. Проверьте настройки VPN macOS.")
        }

        let disconnected = try waitForStatus(timeout: timeout, read: { try run(statusCommand) }) { status in
            status.components(separatedBy: .newlines).first == "Disconnected" ? true : nil
        }
        guard disconnected == true else {
            throw GatewayError("macOS не подтвердила отключение AmneziaWG. Проверьте состояние туннеля в настройках VPN.")
        }
        return true
    }
    private static func waitForStatus<Result>(timeout: TimeInterval, read: () throws -> String,
                                              result: (String) -> Result?) throws -> Result? {
        let deadline = ProcessInfo.processInfo.systemUptime + timeout
        while true {
            if let value = result(try read()) { return value }
            let remaining = deadline - ProcessInfo.processInfo.systemUptime
            if remaining <= 0 { return nil }
            Thread.sleep(forTimeInterval: min(0.3, remaining))
        }
    }
    static func tunnelInterface(in status: String) -> String? {
        let lines = status.components(separatedBy: .newlines).map { $0.trimmingCharacters(in: .whitespaces) }
        guard lines.first == "Connected" else { return nil }
        var sections: [String] = []
        for line in lines.dropFirst() {
            if line.hasSuffix("{") {
                let name = line.prefix { $0 != ":" && $0 != "<" && $0 != "{" }
                sections.append(name.trimmingCharacters(in: .whitespaces))
                continue
            }
            if line == "}" {
                _ = sections.popLast()
                continue
            }
            // ExcludedRoutes can name another active utun used to reach the VPN peer.
            switch sections {
            case ["Extended Status", "IPv4"], ["Extended Status", "IPv6"], ["IPv4"], ["IPv6"]:
                let fields = line.split(separator: ":", maxSplits: 1)
                guard fields.count == 2, fields[0].trimmingCharacters(in: .whitespaces) == "InterfaceName" else { continue }
                let interface = fields[1].trimmingCharacters(in: .whitespaces)
                if interface.range(of: #"^utun[0-9]+$"#, options: .regularExpression) != nil { return interface }
            default:
                continue
            }
        }
        return nil
    }
    static func interface() throws -> String {
        guard let service = connectedService(in: try command(["--nc", "list"])),
              let interface = tunnelInterface(in: try command(["--nc", "status", service])) else {
            throw GatewayError("AmneziaWG не подключён. Нажмите «Подключить AmneziaWG» в Gateway.")
        }
        return interface
    }
}
