import AppKit
import UniformTypeIdentifiers
import WebKit

final class AppDelegate: NSObject, NSApplicationDelegate, WKScriptMessageHandler, WKUIDelegate {
    var window: NSWindow!
    var webView: WKWebView!
    var proc: Process?
    var port = 0
    var token = ""

    func applicationDidFinishLaunching(_ notification: Notification) {
        buildMenu()

        let rect = NSRect(x: 0, y: 0, width: 1160, height: 800)
        window = NSWindow(
            contentRect: rect,
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.title = "blocks"
        window.titlebarAppearsTransparent = true
        window.titleVisibility = .hidden
        window.isMovableByWindowBackground = true
        window.minSize = NSSize(width: 720, height: 520)
        window.center()
        window.setFrameAutosaveName("blocks.window")

        let config = WKWebViewConfiguration()
        config.userContentController.add(self, name: "blocks")
        webView = WKWebView(frame: rect, configuration: config)
        webView.autoresizingMask = [.width, .height]
        webView.uiDelegate = self
        if #available(macOS 13.0, *) {
            // Matches the page background so there is no flash while the UI
            // loads; follows the system appearance.
            webView.underPageBackgroundColor = .clear
        }
        window.contentView = webView

        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)

        startCore()
    }

    // MARK: - Menu (enables Cmd+V/C/X/A in the web view)

    func buildMenu() {
        let main = NSMenu()

        let appItem = NSMenuItem()
        main.addItem(appItem)
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "About blocks", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "Hide blocks", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        appMenu.addItem(withTitle: "Quit blocks", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        appItem.submenu = appMenu

        let fileItem = NSMenuItem()
        main.addItem(fileItem)
        let file = NSMenu(title: "File")
        file.addItem(withTitle: "New Tab", action: #selector(newTab(_:)), keyEquivalent: "n")
        file.addItem(withTitle: "Close Tab", action: #selector(closeTab(_:)), keyEquivalent: "w")
        fileItem.submenu = file

        let editItem = NSMenuItem()
        main.addItem(editItem)
        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Undo", action: Selector(("undo:")), keyEquivalent: "z")
        edit.addItem(withTitle: "Redo", action: Selector(("redo:")), keyEquivalent: "Z")
        edit.addItem(.separator())
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = edit

        let winItem = NSMenuItem()
        main.addItem(winItem)
        let win = NSMenu(title: "Window")
        win.addItem(withTitle: "Minimize", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        win.addItem(withTitle: "Zoom", action: #selector(NSWindow.performZoom(_:)), keyEquivalent: "")
        winItem.submenu = win

        NSApp.mainMenu = main
    }

    func corePath() -> String? {        if let env = ProcessInfo.processInfo.environment["BLOCKS_CORE"], !env.isEmpty {
            return env
        }
        let exe = Bundle.main.executableURL!.deletingLastPathComponent()
        let candidates = [
            exe.appendingPathComponent("blocksd").path,
            exe.deletingLastPathComponent().appendingPathComponent("blocksd").path,
            FileManager.default.currentDirectoryPath + "/core/blocksd",
        ]
        for c in candidates where FileManager.default.fileExists(atPath: c) { return c }
        return nil
    }

    func startCore() {
        guard let bin = corePath() else {
            loadError("blocksd binary not found. Build it with: (cd core && go build -o blocksd ./cmd/blocksd)")
            return
        }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: bin)
        var env = ProcessInfo.processInfo.environment
        env["BLOCKS_CORE"] = bin
        p.environment = env
        let out = Pipe()
        p.standardOutput = out
        p.standardError = Pipe()
        do { try p.run() } catch {
            loadError("Failed to launch blocksd: \(error.localizedDescription)")
            return
        }
        proc = p

        let handle = out.fileHandleForReading
        var buf = Data()
        while true {
            let chunk = handle.availableData
            if chunk.isEmpty { break }
            buf.append(chunk)
            if let nl = buf.firstIndex(of: 0x0A) {
                let line = buf[..<nl]
                if let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any],
                   let p = obj["port"] as? Int, let t = obj["token"] as? String {
                    port = p
                    token = t
                    loadUI()
                }
                break
            }
        }
    }

    func loadUI() {
        let url = URL(string: "http://127.0.0.1:\(port)/#token=\(token)")!
        webView.load(URLRequest(url: url))
    }

    func loadError(_ msg: String) {
        let html = """
        <html><body style="font-family:-apple-system;padding:60px;color:#1c1c1e">
        <h2>blocks</h2><p style="color:#c0392b">\(msg)</p></body></html>
        """
        webView.loadHTMLString(html, baseURL: nil)
    }

    // MARK: - WKScriptMessageHandler

    func userContentController(_ uc: WKUserContentController, didReceive message: WKScriptMessage) {
        guard let body = message.body as? [String: Any],
              let cmd = body["cmd"] as? String else { return }
        switch cmd {
        case "pickFolder": pickFolder()
        case "drag": dragWindow()
        default: break
        }
    }

    func dragWindow() {
        guard let event = NSApp.currentEvent else { return }
        window.performDrag(with: event)
    }

    // MARK: - Tab shortcuts (delegated to the web UI)

    @objc func newTab(_ sender: Any?) {
        webView.evaluateJavaScript("window.blocksHotkey && window.blocksHotkey('newTab')")
    }

    @objc func closeTab(_ sender: Any?) {
        webView.evaluateJavaScript("window.blocksHotkey && window.blocksHotkey('closeTab')")
    }

    func pickFolder() {
        let panel = NSOpenPanel()
        panel.canChooseFiles = false
        panel.canChooseDirectories = true
        panel.canCreateDirectories = true
        panel.allowsMultipleSelection = false
        panel.canCreateDirectories = true
        panel.prompt = "Open"
        panel.message = "Choose a project folder"
        panel.begin { [weak self] resp in
            guard resp == .OK, let url = panel.url else { return }
            guard let self else { return }
            let js = "window.blocksFolderPicked(\(self.jsString(url.path)))"
            self.webView.evaluateJavaScript(js)
        }
    }

    // MARK: - WKUIDelegate

    // Backs target="_blank" links and window.open() (markdown links, status
    // card buttons, previews). WKWebView drops these unless we answer; open
    // web and mail links in the default browser instead of a new web view.
    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let url = navigationAction.request.url,
           let scheme = url.scheme?.lowercased(),
           ["http", "https", "mailto"].contains(scheme) {
            NSWorkspace.shared.open(url)
        }
        return nil
    }

    // Backs <input type="file"> (the composer's attach-image button); without
    // this WKWebView silently ignores the click.
    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping ([URL]?) -> Void) {
        let panel = NSOpenPanel()
        panel.canChooseFiles = true
        panel.canChooseDirectories = false
        panel.allowsMultipleSelection = parameters.allowsMultipleSelection
        panel.allowedContentTypes = [.png, .jpeg, .gif, .webP, .heic, .image]
        panel.begin { resp in
            completionHandler(resp == .OK ? panel.urls : nil)
        }
    }

    // Backs window.confirm() (closing a running tab, deleting a session).
    // Without this WKWebView returns false immediately and never shows a dialog.
    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        let alert = NSAlert()
        alert.messageText = message
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancel")
        guard let window = webView.window else {
            completionHandler(alert.runModal() == .alertFirstButtonReturn)
            return
        }
        alert.beginSheetModal(for: window) { resp in
            completionHandler(resp == .alertFirstButtonReturn)
        }
    }

    func jsString(_ s: String) -> String {
        let data = try! JSONSerialization.data(withJSONObject: [s])
        let arr = String(data: data, encoding: .utf8)!
        return String(arr.dropFirst().dropLast())
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { true }

    func applicationWillTerminate(_ notification: Notification) {
        proc?.terminate()
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.regular)
let delegate = AppDelegate()
app.delegate = delegate
app.run()
