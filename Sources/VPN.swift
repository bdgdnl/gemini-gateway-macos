import Foundation

enum AmneziaVPN {
    private static func command(_ arguments: [String]) throws -> String {
        let p = Process(); p.executableURL = URL(fileURLWithPath: "/usr/sbin/scutil"); p.arguments = arguments
        let output = Pipe(); p.standardOutput = output; p.standardError = FileHandle.nullDevice
        try p.run(); let data = output.fileHandleForReading.readDataToEndOfFile(); p.waitUntilExit()
        guard p.terminationStatus == 0 else { throw GatewayError("macOS не смогла проверить подключение AmneziaWG.") }
        return String(decoding: data, as: UTF8.self)
    }
    static func connectedService(in list: String) -> String? {
        let pattern = #"\(Connected\)\s+([0-9A-Fa-f-]{36})\s+VPN\s+\(org\.amnezia\.awg\)"#
        guard let expression = try? NSRegularExpression(pattern: pattern), let match = expression.firstMatch(in: list, range: NSRange(list.startIndex..., in: list)), let range = Range(match.range(at: 1), in: list) else { return nil }
        return String(list[range])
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
            throw GatewayError("AmneziaWG не подключён. Откройте AmneziaWG, включите туннель и повторите проверку.")
        }
        return interface
    }
}
