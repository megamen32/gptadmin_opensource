import AppKit
import Foundation
import Darwin

enum InstallRole: String, CaseIterable {
    case node, executor
    var title: String {
        self == .node ? "Full (Сервер + Клиент)" : "Клиент (подключить этот компьютер)"
    }
}

enum InstallerError: LocalizedError {
    case message(String)
    var errorDescription: String? { if case let .message(value) = self { return value }; return nil }
}

struct ExistingInstall {
    let role: InstallRole?
    let hubURL: String
    let present: Bool
    let managed: Bool
}

struct InstallerPlan {
    let executable: URL
    let arguments: [String]
    let environment: [String: String]
    let createsLauncher: Bool
}

struct InstallerModel {
    let home: URL
    let resources: URL
    var installDirectory: URL { home.appendingPathComponent(".local/share/gptadmin") }
    var configuration: URL { home.appendingPathComponent(".config/gptadmin/gptadmin.env") }
    var command: URL { home.appendingPathComponent(".local/bin/bezhands") }
    var cli: URL { installDirectory.appendingPathComponent("cli/gptadmin.py") }
    var runtime: URL {
        home.appendingPathComponent("Library/Application Support/GPTAdmin/InstallerRuntime/20261124/\(Self.architecture)/python")
    }
    static var architecture: String {
        #if arch(arm64)
        return "arm64"
        #else
        return "x86_64"
        #endif
    }
    var bundledRuntime: URL { resources.appendingPathComponent("python/\(Self.architecture)/python") }

    static func readEnvironment(_ file: URL) -> [String: String] {
        guard let source = try? String(contentsOf: file, encoding: .utf8) else { return [:] }
        var values: [String: String] = [:]
        for line in source.components(separatedBy: .newlines) {
            let line = line.trimmingCharacters(in: .whitespaces)
            guard !line.hasPrefix("#"), let split = line.firstIndex(of: "=") else { continue }
            let key = String(line[..<split]).trimmingCharacters(in: .whitespaces)
            var value = String(line[line.index(after: split)...]).trimmingCharacters(in: .whitespaces)
            if value.count >= 2 && ((value.first == "\"" && value.last == "\"") || (value.first == "'" && value.last == "'")) {
                value.removeFirst(); value.removeLast()
            }
            values[key] = value
        }
        return values
    }

    func existingInstall() -> ExistingInstall {
        let values = Self.readEnvironment(configuration)
        var role = InstallRole(rawValue: values["GPTADMIN_INSTALL_ROLE"] ?? "")
        if role == nil && values["INSTALL_HUB"] == "false" && values["INSTALL_SHELLMCP"] == "true" { role = .executor }
        let fm = FileManager.default
        let present = fm.fileExists(atPath: configuration.path) ||
            ["gptadmin-node", "gptadmin_hub", "shellmcp"].contains { fm.isExecutableFile(atPath: installDirectory.appendingPathComponent("bin/\($0)").path) }
        let managed = fm.fileExists(atPath: "/etc/gptadmin/gptadmin.env") ||
            fm.fileExists(atPath: "/opt/gptadmin-node/current") ||
            fm.fileExists(atPath: home.appendingPathComponent(".local/share/gptadmin-node/current").path)
        return ExistingInstall(role: role, hubURL: values["HUB_URL"] ?? "", present: present, managed: managed)
    }

    static func normalizedHub(_ text: String) throws -> String {
        let text = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.contains(where: { $0.isNewline || $0.isWhitespace }),
              let parts = URLComponents(string: text), ["http", "https"].contains(parts.scheme?.lowercased() ?? ""),
              let host = parts.host, !host.isEmpty,
              parts.user == nil, parts.password == nil, parts.fragment == nil, parts.query == nil,
              parts.port == nil || ((1...65535).contains(parts.port!)) else {
            throw InstallerError.message("Введите HTTP- или HTTPS-адрес вашего сервера, например https://gptadmin.example.com. Пароль в адресе не нужен.")
        }
        return text.hasSuffix("/") ? String(text.dropLast()) : text
    }

    func environment(role: InstallRole?, hub: String, existing: ExistingInstall) throws -> [String: String] {
        guard let role = role else { throw InstallerError.message("Сначала выберите, что вы хотите сделать.") }
        if existing.managed { throw InstallerError.message("На компьютере найдена системная или управляемая установка Bez Hands. Для неё используйте штатное обновление: этот мастер не заменит её настройки и службы.") }
        if existing.present && (existing.role == nil || existing.role != role) {
            throw InstallerError.message("Найдена установка с другим назначением. Мастер сохранит её. Изменение назначения требует отдельного переноса настроек.")
        }
        let hubValue = role == .executor ? try Self.normalizedHub(hub) : ""
        if existing.present && role == .executor {
            let previousHub = try Self.normalizedHub(existing.hubURL)
            if previousHub != hubValue {
                throw InstallerError.message("При обновлении сохраняется прежний адрес Bez Hands. Для смены адреса измените настройки существующего подключения.")
            }
        }
        var env = ProcessInfo.processInfo.environment
        // Only the existing public installer performs installation and lifecycle changes.
        // Clear inherited installer overrides so the visible selection is authoritative.
        for key in ["RELEASES_URL", "PKG_ALL_URL", "PKG_HUB_URL", "PKG_SHELLMCP_URL", "PKG_PLATFORM_URL",
                    "GPTADMIN_UPDATE_SKIP_MANIFEST", "GPTADMIN_RELEASE_MATRIX_URL", "HUB_URL", "PYTHONHOME", "PYTHONPATH"] {
            env.removeValue(forKey: key)
        }
        env["PATH"] = runtime.appendingPathComponent("bin").path + ":/usr/bin:/bin:/usr/sbin:/sbin"
        env["PYTHONUNBUFFERED"] = "1"
        env["PYTHONNOUSERSITE"] = "1"
        if env["SSL_CERT_FILE"] == nil && FileManager.default.fileExists(atPath: "/etc/ssl/cert.pem") { env["SSL_CERT_FILE"] = "/etc/ssl/cert.pem" }
        env["GPTADMIN_INSTALL_MODE"] = "user"
        env["GPTADMIN_USER_HOME"] = home.path
        env["GPTADMIN_INSTALL_ROLE"] = role.rawValue
        env["GPTADMIN_INSTALL_ACTION"] = existing.present ? "update" : "setup"
        env["GPTADMIN_INSTALL_SILENT"] = "1"
        env["GPTADMIN_DOWNLOAD_QUIET"] = "1"
        env["GPTADMIN_HOME"] = installDirectory.path
        env["GPTADMIN_CONFIG_DIR"] = configuration.deletingLastPathComponent().path
        env["GPTADMIN_CLI_PATH"] = cli.path
        if existing.present { env.removeValue(forKey: "CLI_URL") }
        else { env["CLI_URL"] = resources.appendingPathComponent("cli.py").absoluteString }
        env["GPTADMIN_SETUP_HUB_URL"] = hubValue
        env["GPTADMIN_SETUP_TUNNEL"] = "frp"
        return env
    }

    func plan(role: InstallRole?, hub: String, existing: ExistingInstall, reinstall: Bool = false) throws -> InstallerPlan {
        var env = try environment(role: role, hub: hub, existing: existing)
        if existing.present {
            // An older DMG must never copy its bundled CLI over a newer installed
            // CLI before an update. Execute the saved entry point directly.
            let fm = FileManager.default
            let installed: URL
            var directory = ObjCBool(false)
            if fm.fileExists(atPath: cli.path, isDirectory: &directory), !directory.boolValue {
                installed = cli
            } else if let text = try? String(contentsOf: command, encoding: .utf8),
                      text.components(separatedBy: .newlines).first?.contains("python") == true {
                installed = command
            } else {
                throw InstallerError.message("Не найден CLI существующей установки. Используйте её штатное восстановление; мастер сохранит настройки и доступы.")
            }
            env["GPTADMIN_CLI_PATH"] = installed.path
            return InstallerPlan(executable: runtime.appendingPathComponent("bin/python3"),
                                 arguments: [installed.path, "--user", "update"] + (reinstall ? ["--force"] : []), environment: env,
                                 createsLauncher: installed == cli)
        }
        return InstallerPlan(executable: URL(fileURLWithPath: "/bin/bash"),
                             arguments: [resources.appendingPathComponent("install.sh").path],
                             environment: env, createsLauncher: true)
    }

    func installIndicator(role: InstallRole, enabled: Bool) throws {
        let fm = FileManager.default
        let folder = installDirectory.appendingPathComponent("setup")
        let helper = folder.appendingPathComponent("gptadmin-status")
        let bundled = resources.deletingLastPathComponent().appendingPathComponent("MacOS/gptadmin-status")
        try fm.createDirectory(at: folder, withIntermediateDirectories: true)
        let staged = folder.appendingPathComponent(UUID().uuidString)
        try fm.copyItem(at: bundled, to: staged)
        if fm.fileExists(atPath: helper.path) { _ = try fm.replaceItemAt(helper, withItemAt: staged) }
        else { try fm.moveItem(at: staged, to: helper) }
        let env = Self.readEnvironment(configuration)
        let port = Int(env["HUB_PORT"] ?? "9001") ?? 9001
        let url: String
        if role == .node { url = "http://127.0.0.1:\(port)" }
        else { url = try Self.normalizedHub(env["HUB_URL"] ?? "") }
        let data = try JSONSerialization.data(withJSONObject: ["install_id":"desktop", "role":role.rawValue, "hub_url":url])
        try data.write(to: folder.appendingPathComponent("install-result.json"), options: .atomic)
        let task = Process(); task.executableURL = helper; task.arguments = [enabled ? "show" : "hide"]
        try task.run()
    }

    func prepareRuntime() throws {
        let fm = FileManager.default
        let source = bundledRuntime
        guard fm.isExecutableFile(atPath: source.appendingPathComponent("bin/python3").path) else {
            throw InstallerError.message("В установщике отсутствует необходимый компонент. Скачайте полный образ Bez Hands с официального сайта.")
        }
        if !fm.isExecutableFile(atPath: runtime.appendingPathComponent("bin/python3").path) {
            let parent = runtime.deletingLastPathComponent()
            try fm.createDirectory(at: parent, withIntermediateDirectories: true)
            let staging = parent.appendingPathComponent("python.new-" + UUID().uuidString)
            try fm.copyItem(at: source, to: staging)
            if !fm.fileExists(atPath: runtime.path) { try fm.moveItem(at: staging, to: runtime) }
            else { try fm.removeItem(at: staging) }
        }
    }

    func installCommandWrapper() throws {
        // A stable interpreter is needed after the DMG is unmounted or the app moved.
        // The reviewed CLI keeps its own file path for in-place updates; the command is a small launcher.
        func quote(_ value: String) -> String { "'" + value.replacingOccurrences(of: "'", with: "'\\''") + "'" }
        let source = "#!/bin/sh\n" +
            "export GPTADMIN_INSTALL_MODE=user\n" +
            "export GPTADMIN_USER_HOME=" + quote(home.path) + "\n" +
            "export GPTADMIN_HOME=" + quote(installDirectory.path) + "\n" +
            "export GPTADMIN_CONFIG_DIR=" + quote(configuration.deletingLastPathComponent().path) + "\n" +
            "export GPTADMIN_CLI_PATH=" + quote(cli.path) + "\n" +
            "export PATH=" + quote(runtime.appendingPathComponent("bin").path) + ":/usr/bin:/bin:/usr/sbin:/sbin\n" +
            "unset PYTHONHOME PYTHONPATH\nexport PYTHONNOUSERSITE=1\n" +
            "if [ -f /etc/ssl/cert.pem ] && [ -z \"${SSL_CERT_FILE:-}\" ]; then export SSL_CERT_FILE=/etc/ssl/cert.pem; fi\n" +
            "exec " + quote(runtime.appendingPathComponent("bin/python3").path) + " " + quote(cli.path) + " \"$@\"\n"
        try FileManager.default.createDirectory(at: command.deletingLastPathComponent(), withIntermediateDirectories: true)
        let staging = command.deletingLastPathComponent().appendingPathComponent("bezhands.new-" + UUID().uuidString)
        try source.write(to: staging, atomically: false, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: staging.path)
        if rename(staging.path, command.path) != 0 { throw InstallerError.message("Не удалось сохранить команду Bez Hands.") }
    }
}

final class InstallerApp: NSObject, NSApplicationDelegate, NSWindowDelegate {
    private var window: NSWindow!
    private let model = InstallerModel(home: FileManager.default.homeDirectoryForCurrentUser, resources: Bundle.main.resourceURL!)
    private let isUISmoke = CommandLine.arguments.contains("--ui-smoke")
    private var existing: ExistingInstall!
    private var selected: InstallRole?
    private var reinstall = false
    private var running = false
    private var completed = false
    private var process: Process?
    private var detailsWindow: NSWindow?
    private var openURL: URL?
    private let heading = NSTextField(labelWithString: "Установить Bez Hands")
    private let subtitle = NSTextField(wrappingLabelWithString: "Выберите, как вы хотите пользоваться Bez Hands на этом Mac.")
    private let node = NSButton(radioButtonWithTitle: InstallRole.node.title, target: nil, action: nil)
    private let executor = NSButton(radioButtonWithTitle: InstallRole.executor.title, target: nil, action: nil)
    private let hub = NSTextField(string: "")
    private let indicator = NSButton(checkboxWithTitle: "Показывать Bez Hands в строке меню", target: nil, action: nil)
    private let hubLabel = NSTextField(labelWithString: "Адрес вашего сервера")
    private let status = NSTextField(wrappingLabelWithString: "")
    private let progress = NSProgressIndicator()
    private let primary = NSButton(title: "Установить", target: nil, action: nil)
    private let detailsButton = NSButton(title: "Показать подробности", target: nil, action: nil)
    private let logs = NSTextView()
    private let scroll = NSScrollView()
    private let password = NSSecureTextField(string: "")
    private let passwordLabel = NSTextField(labelWithString: "Пароль для первого входа")
    private let copyPassword = NSButton(title: "Скопировать пароль", target: nil, action: nil)
    private var pendingLog = ""

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(isUISmoke ? .prohibited : .regular)
        let menu = NSMenu()
        let top = NSMenuItem(); let appMenu = NSMenu()
        appMenu.addItem(withTitle: "Завершить установщик", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        top.submenu = appMenu; menu.addItem(top); NSApp.mainMenu = menu
        window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 740, height: 610), styleMask: [.titled, .closable, .miniaturizable], backing: .buffered, defer: false)
        window.title = "Bez Hands"; window.center(); window.delegate = self
        let content = window.contentView!
        content.wantsLayer = true
        heading.font = .systemFont(ofSize: 27, weight: .semibold)
        heading.frame = NSRect(x: 32, y: 540, width: 676, height: 38)
        subtitle.frame = NSRect(x: 32, y: 486, width: 676, height: 48)
        subtitle.font = .systemFont(ofSize: 14); subtitle.textColor = .secondaryLabelColor
        node.frame = NSRect(x: 32, y: 438, width: 676, height: 28)
        executor.frame = NSRect(x: 32, y: 352, width: 676, height: 28)
        node.font = .systemFont(ofSize: 16, weight: .medium); executor.font = node.font
        let firstNote = NSTextField(wrappingLabelWithString: "Создать свой центр управления. Из него ваш ИИ сможет работать с подключёнными компьютерами.")
        firstNote.frame = NSRect(x: 54, y: 386, width: 640, height: 48); firstNote.textColor = .secondaryLabelColor
        let secondNote = NSTextField(wrappingLabelWithString: "У вас уже есть Bez Hands или администратор дал вам его адрес. Этот Mac появится в существующем центре.")
        secondNote.frame = NSRect(x: 54, y: 300, width: 640, height: 48); secondNote.textColor = .secondaryLabelColor
        hubLabel.frame = NSRect(x: 54, y: 269, width: 630, height: 22)
        hub.frame = NSRect(x: 54, y: 232, width: 630, height: 30)
        hub.placeholderString = "https://gptadmin.example.com"
        hub.isHidden = true; hubLabel.isHidden = true
        indicator.frame = NSRect(x: 32, y: 203, width: 676, height: 24)
        content.addSubview(indicator)
        status.frame = NSRect(x: 32, y: 140, width: 676, height: 60)
        status.font = .systemFont(ofSize: 13)
        status.stringValue = "Установка для вашего пользователя. Bez Hands будет запускаться при входе в macOS."
        progress.frame = NSRect(x: 32, y: 121, width: 676, height: 10)
        progress.style = .bar; progress.isIndeterminate = true; progress.isHidden = true
        primary.frame = NSRect(x: 542, y: 25, width: 166, height: 36)
        primary.bezelStyle = .rounded; primary.keyEquivalent = "\r"; primary.isEnabled = false
        detailsButton.frame = NSRect(x: 25, y: 27, width: 225, height: 32); detailsButton.bezelStyle = .inline
        detailsButton.isHidden = true
        passwordLabel.frame = NSRect(x: 32, y: 330, width: 676, height: 22)
        password.frame = NSRect(x: 32, y: 294, width: 430, height: 30)
        copyPassword.frame = NSRect(x: 478, y: 292, width: 230, height: 34); copyPassword.bezelStyle = .rounded
        password.isHidden = true; passwordLabel.isHidden = true; copyPassword.isHidden = true
        scroll.frame = NSRect(x: 32, y: 82, width: 676, height: 170)
        scroll.hasVerticalScroller = true; scroll.borderType = .bezelBorder; scroll.documentView = logs; scroll.isHidden = true
        logs.isEditable = false; logs.font = .monospacedSystemFont(ofSize: 11, weight: .regular)
        logs.autoresizingMask = [.width]; logs.isVerticallyResizable = true
        for view in [heading, subtitle, node, firstNote, executor, secondNote, hubLabel, hub, status, progress, primary, detailsButton, passwordLabel, password, copyPassword] { content.addSubview(view) }
        node.target = self; node.action = #selector(chooseNode)
        executor.target = self; executor.action = #selector(chooseExecutor)
        primary.target = self; primary.action = #selector(startOrOpen)
        detailsButton.target = self; detailsButton.action = #selector(toggleDetails)
        copyPassword.target = self; copyPassword.action = #selector(copyInitialPassword)
        // Read-only UI diagnostics render a new-user flow even on a build Mac
        // that already has GPT Admin. Installation is disabled in this mode.
        existing = isUISmoke ? ExistingInstall(role: nil, hubURL: "", present: false, managed: false) : model.existingInstall()
        let preference = model.home.appendingPathComponent("Library/Application Support/GPTAdmin/status/desktop/visible")
        let prior = try? String(contentsOf: preference, encoding: .utf8)
        indicator.state = (prior.map { $0 == "1" } ?? !existing.present) ? .on : .off
        if existing.present, let role = existing.role {
            selected = role
            node.title = "Обновить"; executor.title = "Переустановить"
            node.state = .on; executor.state = .off
            node.action = #selector(chooseMaintenance(_:)); executor.action = node.action
            firstNote.stringValue = "Установить новую версию, если она доступна."
            secondNote.stringValue = "Заново установить файлы программы, даже если версия уже актуальна."
            hub.stringValue = existing.hubURL; hub.isEditable = false
            hub.isHidden = role != .executor; hubLabel.isHidden = role != .executor
            heading.stringValue = "Bez Hands уже установлен"; primary.title = "Обновить"; primary.isEnabled = true
            subtitle.stringValue = role.title
            status.stringValue = "Найдена существующая установка. Её назначение, адрес подключения и доступы будут сохранены."
        }
        if existing.managed || (existing.present && existing.role == nil) {
            node.isEnabled = false; executor.isEnabled = false
            primary.isEnabled = false
            status.stringValue = "Найдена управляемая или более ранняя установка. Этот мастер не заменяет её службы. Используйте штатное обновление существующего Bez Hands."
        }
        if !isUISmoke { window.makeKeyAndOrderFront(nil); NSApp.activate(ignoringOtherApps: true) }
        if let index = CommandLine.arguments.firstIndex(of: "--ui-smoke"), CommandLine.arguments.count > index + 1 {
            let output = CommandLine.arguments[index + 1]
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) {
                func capture(_ file: URL) throws {
                    content.layoutSubtreeIfNeeded()
                    guard let bitmap = content.bitmapImageRepForCachingDisplay(in: content.bounds),
                          bitmap.pixelsWide > 0 else { throw InstallerError.message("GUI bitmap unavailable") }
                    content.cacheDisplay(in: content.bounds, to: bitmap)
                    guard let data = bitmap.representation(using: .png, properties: [:]) else { throw InstallerError.message("GUI PNG unavailable") }
                    try data.write(to: file)
                }
                do {
                    let base = URL(fileURLWithPath: output)
                    guard self.window.title == "Bez Hands", self.heading.stringValue == "Установить Bez Hands",
                          self.node.title == "Full (Сервер + Клиент)", self.executor.title == "Клиент (подключить этот компьютер)",
                          self.hubLabel.stringValue == "Адрес вашего сервера" else { throw InstallerError.message("Wizard presentation labels do not match") }
                    guard self.selected == nil, !self.primary.isEnabled, self.node.state == .off, self.executor.state == .off else { throw InstallerError.message("New install preselected a role") }
                    try capture(base)
                    self.chooseNode()
                    guard self.selected == .node, self.primary.isEnabled, self.hub.isHidden else { throw InstallerError.message("Node UI selection failed") }
                    try capture(base.deletingPathExtension().appendingPathExtension("node.png"))
                    self.chooseExecutor(); self.hub.stringValue = "https://gptadmin.example.com"
                    guard self.selected == .executor, self.primary.isEnabled, !self.hub.isHidden else { throw InstallerError.message("Executor UI selection failed") }
                    try capture(base.deletingPathExtension().appendingPathExtension("executor.png"))
                    print("PASS: native fresh, node and executor views rendered; no role preselected; installation disabled")
                    exit(0)
                }
                catch { fputs("\(error)\n", stderr); exit(2) }
            }
        }
    }

    @objc private func chooseNode() { select(.node) }
    @objc private func chooseExecutor() { select(.executor) }
    private func select(_ role: InstallRole) {
        guard !running, !existing.present else { return }
        selected = role; node.state = role == .node ? .on : .off; executor.state = role == .executor ? .on : .off
        hub.isHidden = role != .executor; hubLabel.isHidden = role != .executor; primary.isEnabled = !existing.managed
        if role == .executor { window.makeFirstResponder(hub) }
    }

    @objc private func copyInitialPassword() {
        NSPasteboard.general.clearContents(); NSPasteboard.general.setString(password.stringValue, forType: .string)
    }
    @objc private func toggleDetails() {
        if detailsWindow == nil {
            let detail = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 700, height: 400), styleMask: [.titled, .closable, .resizable], backing: .buffered, defer: false)
            detail.title = "Подробности установки"; detail.isReleasedWhenClosed = false
            scroll.frame = detail.contentView!.bounds; scroll.autoresizingMask = [.width, .height]
            scroll.isHidden = false; detail.contentView!.addSubview(scroll); detail.center(); detailsWindow = detail
        }
        detailsWindow?.makeKeyAndOrderFront(nil)
    }
    private func appendLog(_ chunk: String, finish: Bool = false) {
        pendingLog += chunk
        var lines = pendingLog.components(separatedBy: .newlines)
        pendingLog = finish ? "" : (lines.popLast() ?? "")
        for line in lines {
            let hidden = ["token", "password", "пароль", "secret", "credential"].contains { line.lowercased().contains($0) }
            let safe = hidden ? "[Сведения о доступе скрыты]" : line
            logs.textStorage?.append(NSAttributedString(string: safe + "\n"))
        }
        if logs.string.count > 40000 { logs.string = String(logs.string.suffix(30000)) }
        logs.scrollToEndOfDocument(nil)
    }
    @objc private func chooseMaintenance(_ sender: NSButton) {
        reinstall = sender === executor
        primary.title = sender.title
    }
    @objc private func startOrOpen() {
        guard !isUISmoke else { return }
        if completed { if let url = openURL { NSWorkspace.shared.open(url) }; NSApp.terminate(nil); return }
        do {
            let current = model.existingInstall()
            guard current.present == existing.present, current.role == existing.role, current.hubURL == existing.hubURL else {
                throw InstallerError.message("Установка изменилась. Откройте мастер заново.")
            }
            let plan = try model.plan(role: selected, hub: hub.stringValue, existing: current, reinstall: reinstall)
            guard let role = selected else { return }
            let showStatus = indicator.state == .on
            indicator.isEnabled = false
            running = true; primary.isEnabled = false; node.isEnabled = false; executor.isEnabled = false; hub.isEnabled = false
            status.textColor = .labelColor
            progress.isHidden = false; progress.startAnimation(nil)
            status.stringValue = "Подготавливаем компоненты. Оставьте установщик открытым до завершения."
            detailsButton.isHidden = false
            DispatchQueue.global(qos: .userInitiated).async {
                do {
                    try self.model.prepareRuntime()
                    let task = Process(); let pipe = Pipe()
                    task.executableURL = plan.executable
                    task.arguments = plan.arguments
                    task.environment = plan.environment; task.standardInput = FileHandle.nullDevice
                    task.standardOutput = pipe; task.standardError = pipe
                    pipe.fileHandleForReading.readabilityHandler = { handle in
                        let data = handle.availableData
                        if !data.isEmpty {
                            let value = String(decoding: data, as: UTF8.self)
                            DispatchQueue.main.async { self.appendLog(value) }
                        }
                    }
                    DispatchQueue.main.async { self.process = task; self.status.stringValue = "Скачиваем и устанавливаем Bez Hands. Это может занять несколько минут." }
                    try task.run(); task.waitUntilExit()
                    pipe.fileHandleForReading.readabilityHandler = nil
                    let rest = pipe.fileHandleForReading.readDataToEndOfFile()
                    DispatchQueue.main.async { self.appendLog(String(decoding: rest, as: UTF8.self), finish: true) }
                    guard task.terminationStatus == 0 else { throw InstallerError.message("Установка остановилась с ошибкой. Откройте подробности и повторите попытку после устранения причины.") }
                    let executable = self.model.installDirectory.appendingPathComponent(role == .node ? "bin/gptadmin-node" : "bin/shellmcp")
                    guard FileManager.default.isExecutableFile(atPath: executable.path) else { throw InstallerError.message("Программа не найдена после установки. Установка не завершена.") }
                    if plan.createsLauncher { try self.model.installCommandWrapper() }
                    try self.model.installIndicator(role: role, enabled: showStatus)
                    DispatchQueue.main.async { self.finish(role: role, updating: current.present) }
                } catch { DispatchQueue.main.async { self.fail(error) } }
            }
        } catch { fail(error) }
    }
    private func finish(role: InstallRole, updating: Bool) {
        running = false; completed = true; progress.stopAnimation(nil); progress.isHidden = true
        node.isHidden = true; executor.isHidden = true; hub.isHidden = true; hubLabel.isHidden = true
        // Hide the role explanatory text, keeping only the final summary and action.
        for view in window.contentView!.subviews where view !== heading && view !== subtitle && view !== status && view !== primary && view !== detailsButton && view !== scroll && view !== password && view !== passwordLabel && view !== copyPassword { view.isHidden = true }
        primary.isEnabled = true
        let maintenanceTitle = reinstall ? "Bez Hands переустановлен" : "Bez Hands обновлён"
        if role == .executor {
            heading.stringValue = updating ? maintenanceTitle : "Этот Mac готов к подключению"
            subtitle.stringValue = "Bez Hands будет запускаться при входе в macOS."
            status.stringValue = updating
                ? "Настройки подключения сохранены. Статус компьютера можно посмотреть в центре управления."
                : "Администратор вашего Bez Hands должен подтвердить этот Mac. После подтверждения им можно будет управлять."
            primary.title = "Готово"
        } else {
            let env = InstallerModel.readEnvironment(model.configuration)
            let port = Int(env["HUB_PORT"] ?? "9001") ?? 9001
            openURL = URL(string: "http://127.0.0.1:\(port)/admin")
            heading.stringValue = updating ? maintenanceTitle : "Bez Hands установлен"
            subtitle.stringValue = "Откройте панель и подключите своего ИИ. Компьютер будет доступен, пока вы вошли в macOS."
            if !updating, let value = env["ADMIN_PASSWORD"], !value.isEmpty {
                password.stringValue = value; password.isHidden = false; passwordLabel.isHidden = false; copyPassword.isHidden = false
            }
            status.stringValue = updating ? "Настройки и данные для входа сохранены." : "Сохраните пароль для первого входа. Он также остаётся в локальных настройках Bez Hands."
            primary.title = "Открыть Bez Hands"
        }
    }
    private func fail(_ error: Error) {
        indicator.isEnabled = true
        running = false; process = nil; progress.stopAnimation(nil); progress.isHidden = true
        status.stringValue = error.localizedDescription; status.textColor = .systemRed
        primary.title = "Повторить"; primary.isEnabled = selected != nil && !existing.managed
        node.isEnabled = !existing.managed; executor.isEnabled = !existing.managed
        if !existing.present { hub.isEnabled = true }
    }
    func windowShouldClose(_ sender: NSWindow) -> Bool { !running }
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        if running { NSSound.beep(); status.stringValue = "Установка ещё выполняется. Дождитесь завершения текущего шага."; return .terminateCancel }
        return .terminateNow
    }
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { true }
}

func runSelfTest() throws {
    let home = URL(fileURLWithPath: "/tmp/GPT Admin model self test")
    let model = InstallerModel(home: home, resources: URL(fileURLWithPath: "/tmp/Reviewed App.app/Contents/Resources"))
    let fresh = ExistingInstall(role: nil, hubURL: "", present: false, managed: false)
    do { _ = try model.environment(role: nil, hub: "", existing: fresh); throw InstallerError.message("missing role accepted") }
    catch InstallerError.message(let value) where value == "missing role accepted" { throw InstallerError.message(value) }
    catch { }
    for value in ["ftp://example.com", "https://user:password@example.com", "https://example.com#fragment", "https://example.com?token=secret", "https://example.com\nignored", "", "$(touch /tmp/unsafe)"] {
        do { _ = try InstallerModel.normalizedHub(value); throw InstallerError.message("unsafe hub accepted: \(value)") }
        catch InstallerError.message(let message) where message.hasPrefix("unsafe hub accepted") { throw InstallerError.message(message) }
        catch { }
    }
    let node = try model.environment(role: .node, hub: "", existing: fresh)
    guard node["GPTADMIN_INSTALL_ROLE"] == "node", node["GPTADMIN_SETUP_HUB_URL"] == "", node["GPTADMIN_INSTALL_ACTION"] == "setup", node["CLI_URL"]?.hasPrefix("file://") == true else { throw InstallerError.message("node plan failed") }
    let executor = try model.environment(role: .executor, hub: "https://example.com/", existing: fresh)
    guard executor["GPTADMIN_INSTALL_ROLE"] == "executor", executor["GPTADMIN_SETUP_HUB_URL"] == "https://example.com" else { throw InstallerError.message("executor plan failed") }
    guard try InstallerModel.normalizedHub("http://203.0.113.10:9001/") == "http://203.0.113.10:9001" else { throw InstallerError.message("local HTTP hub rejected") }
    let existing = ExistingInstall(role: .executor, hubURL: "https://example.com", present: true, managed: false)
    guard try model.environment(role: .executor, hub: existing.hubURL, existing: existing)["GPTADMIN_INSTALL_ACTION"] == "update" else { throw InstallerError.message("update plan failed") }
    do { _ = try model.environment(role: .node, hub: "", existing: existing); throw InstallerError.message("role migration accepted") }
    catch InstallerError.message(let value) where value == "role migration accepted" { throw InstallerError.message(value) }
    catch { }
    guard FileManager.default.isExecutableFile(atPath: Bundle.main.resourceURL!.appendingPathComponent("python/\(InstallerModel.architecture)/python/bin/python3").path) else { throw InstallerError.message("bundled Python is missing") }
    print("PASS: explicit roles, HTTP(S) address validation, argument environment, update identity boundaries, bundled Python present; no installation performed")
}

func runCommandSmoke(root: URL) throws {
    let fm = FileManager.default
    guard !fm.fileExists(atPath: root.path) else { throw InstallerError.message("Command smoke requires a new isolated directory") }
    try fm.createDirectory(at: root, withIntermediateDirectories: true)
    let model = InstallerModel(home: root, resources: Bundle.main.resourceURL!)
    try model.prepareRuntime()
    try fm.createDirectory(at: model.cli.deletingLastPathComponent(), withIntermediateDirectories: true)
    try fm.copyItem(at: model.resources.appendingPathComponent("cli.py"), to: model.cli)
    try model.installCommandWrapper()
    let process = Process(); let pipe = Pipe()
    process.executableURL = model.command
    process.arguments = ["--user", "--help"]
    process.environment = ["HOME": root.path, "GPTADMIN_USER_HOME": root.path, "PATH": "/usr/bin:/bin", "LANG": "en_US.UTF-8"]
    process.standardOutput = pipe; process.standardError = pipe; process.standardInput = FileHandle.nullDevice
    try process.run()
    let result = String(decoding: pipe.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
    process.waitUntilExit()
    guard process.terminationStatus == 0, result.contains("usage: bezhands"), result.contains("setup") else {
        throw InstallerError.message("Real bundled CLI help failed: \(result.prefix(1200))")
    }
    let installedBytes = try Data(contentsOf: model.cli)
    let olderBundle = root.appendingPathComponent("older bundle/Contents/Resources")
    try fm.createDirectory(at: olderBundle, withIntermediateDirectories: true)
    try "# Older bundle payload must not replace the installed CLI.\n".write(to: olderBundle.appendingPathComponent("cli.py"), atomically: false, encoding: .utf8)
    let updateModel = InstallerModel(home: root, resources: olderBundle)
    let existing = ExistingInstall(role: .node, hubURL: "", present: true, managed: false)
    let update = try updateModel.plan(role: .node, hub: "", existing: existing)
    guard update.executable == model.runtime.appendingPathComponent("bin/python3"),
          update.arguments == [model.cli.path, "--user", "update"],
          update.environment["CLI_URL"] == nil,
          update.environment["GPTADMIN_CLI_PATH"] == model.cli.path else {
        throw InstallerError.message("Existing installation would execute the bundle bootstrap")
    }
    let updateProcess = Process(); let updatePipe = Pipe()
    updateProcess.executableURL = update.executable
    // --help is handled by the real CLI parser before any update is invoked.
    updateProcess.arguments = update.arguments + ["--help"]
    updateProcess.environment = update.environment
    updateProcess.standardInput = FileHandle.nullDevice
    updateProcess.standardOutput = updatePipe; updateProcess.standardError = updatePipe
    try updateProcess.run()
    let updateResult = String(decoding: updatePipe.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
    updateProcess.waitUntilExit()
    guard updateProcess.terminationStatus == 0, updateResult.contains("--auto"),
          try Data(contentsOf: model.cli) == installedBytes else {
        throw InstallerError.message("Existing CLI update plan failed or replaced the installed CLI")
    }
    print("PASS: relocated Python and permanent launcher execute the real CLI; existing update uses the installed CLI and leaves its bytes unchanged; no installation performed")
}

if CommandLine.arguments.contains("--self-test") {
    do { try runSelfTest(); exit(0) } catch { fputs("\(error.localizedDescription)\n", stderr); exit(1) }
}
if let index = CommandLine.arguments.firstIndex(of: "--command-smoke"), CommandLine.arguments.count > index + 1 {
    do { try runCommandSmoke(root: URL(fileURLWithPath: CommandLine.arguments[index + 1])); exit(0) }
    catch { fputs("\(error.localizedDescription)\n", stderr); exit(1) }
}
let app = NSApplication.shared
let delegate = InstallerApp()
app.delegate = delegate
app.run()
