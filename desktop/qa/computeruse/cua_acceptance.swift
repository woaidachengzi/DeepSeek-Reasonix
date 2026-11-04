import AppKit
import WebKit
import CryptoKit
import ImageIO

private let latencyFlag = "--measure-local-latency"
private let inputFlag = "--allow-local-input"
private let permissionStatusFlag = "--check-local-latency-permissions"

private struct WireReply {
    var body: [String:Any] = [:]
    var bytes = 0
    var pipeNanos: UInt64 = 0
    var jsonNanos: UInt64 = 0
    var accepted: Bool { body["is_error"] as? Bool == false }
}

private func nowNanos() -> UInt64 { DispatchTime.now().uptimeNanoseconds }
private func milliseconds(_ nanos: UInt64) -> Double { Double(nanos) / 1_000_000 }

private func latencyPoint(_ reply: [String:Any], width: Int, height: Int) -> (capture: String, x: Double, y: Double)? {
    guard let result = reply["result"] as? [String:Any],
          let capture = result["capture_id"] as? String, !capture.isEmpty,
          let elements = result["elements"] as? [[String:Any]] else { return nil }
    let buttons = elements.filter { $0["role"] as? String == "AXButton" && $0["label"] as? String == "Cua 本地测试按钮" }
    guard buttons.count == 1, let frame = buttons[0]["screenshot_frame"] as? [String:Double],
          let x = frame["x"], let y = frame["y"], let w = frame["w"], let h = frame["h"],
          [x,y,w,h].allSatisfy(\.isFinite), x >= 0, y >= 0, w > 0, h > 0,
          x + w <= Double(width), y + h <= Double(height) else { return nil }
    return (capture, x + w/2, y + h/2)
}

private func latencyStats(_ values: [Double]) -> [String:Double] {
    let sorted = values.sorted()
    let mid = sorted.count/2
    let median = sorted.count.isMultiple(of: 2) ? (sorted[mid-1] + sorted[mid])/2 : sorted[mid]
    return ["median":median, "max":sorted[sorted.count-1]]
}

private func writeLatencyReport(_ report: [String:Any]) {
    guard let data = try? JSONSerialization.data(withJSONObject: report, options: [.sortedKeys]) else { return }
    FileHandle.standardOutput.write(data + Data([10]))
}

final class Fixture: NSObject, NSApplicationDelegate {
    lazy var sourceFingerprint = SHA256.hash(data: try! Data(contentsOf: Bundle.main.resourceURL!.appendingPathComponent("upstream.json"))).map { String(format:"%02x",$0) }.joined()
    let window = NSWindow(contentRect: NSRect(x: 180, y: 180, width: 720, height: 480), styleMask: [.titled, .closable, .miniaturizable], backing: .buffered, defer: false)
    let field = NSTextField(frame: NSRect(x: 30, y: 365, width: 600, height: 32))
    let status = NSTextField(labelWithString: "等待临时授权，只测试本窗口。")
    var count = 0
    var lastClickNanos: UInt64 = 0
    let web = WKWebView(frame: NSRect(x: 30, y: 20, width: 650, height: 225))
    var busy = false
    var process: Process!
    var input: FileHandle!
    var output: FileHandle!
    var buffer = Data()
    var sequence = 0
    let workerQueue = DispatchQueue(label: "io.reasonix.cua.qa.worker")
    var timer: Timer?
    var latencyDeadline: Timer?
    var latencyRuns: Int?
    var latencyFinished = false
    var sentryTimer: Timer?
    var sentryDirectory: URL?
    var sentryMonitoring = false
    var sentryBegin: Date?
    var sentryFocusChanges = 0
    var sentryPointerChanges = 0
    var sentryKeyEvents = 0
    var sentryOrigin = NSPoint.zero
    var sentryLast = Data()
    var activationObserver: NSObjectProtocol?
    var keyObserver: Any?
    func applicationDidFinishLaunching(_ notification: Notification) {
        window.title = "Reasonix Cua QA · 仅本地测试"
        field.placeholderString = "Cua 验收文本框"
        field.setAccessibilityLabel("Cua 验收文本框")
        window.contentView!.addSubview(field)
        let button = NSButton(title: "Cua 本地测试按钮", target: self, action: #selector(clicked))
        button.frame = NSRect(x: 30, y: 310, width: 250, height: 36)
        window.contentView!.addSubview(button)
        status.frame = NSRect(x: 30, y: 265, width: 650, height: 30)
        window.contentView!.addSubview(status)
        web.loadHTMLString("<html><body><h3>本地网页验收</h3><label>网页测试文本 <input aria-label='网页测试文本'></label><button onclick='this.textContent=\"网页点击成功\"'>网页测试按钮</button></body></html>", baseURL: nil)
        window.contentView!.addSubview(web)
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
        if let runs = latencyRuns {
            startLatency(runs)
            return
        }
        activationObserver = NSWorkspace.shared.notificationCenter.addObserver(forName: NSWorkspace.didActivateApplicationNotification, object: nil, queue: .main) { note in
            guard self.sentryMonitoring,
                  let app = note.userInfo?[NSWorkspace.applicationUserInfoKey] as? NSRunningApplication,
                  app.processIdentifier != getpid() else { return }
            self.sentryFocusChanges += 1
        }
        keyObserver = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { event in
            if self.sentryMonitoring { self.sentryKeyEvents += 1 }
            return event
        }
        sentryTimer = Timer.scheduledTimer(withTimeInterval: 0.02, repeats: true) { _ in self.sentryTick() }
        do { try startWorker() } catch { log(["launch_error": "\(error)"]); return }
        workerQueue.async { self.log(self.call(["action":"status"])) }
        timer = Timer.scheduledTimer(withTimeInterval: 0.5, repeats: true) { _ in
            let flag = "/private/tmp/reasonix-cua-qa-command"
            guard let command = try? String(contentsOfFile: flag, encoding: .utf8) else { return }
            try? FileManager.default.removeItem(atPath: flag)
            guard !self.busy else { return }
            self.busy = true
            self.workerQueue.async { self.run(command.trimmingCharacters(in: .whitespacesAndNewlines)) }
        }
    }
    func startWorker() throws {
        process = Process()
        process.executableURL = Bundle.main.executableURL!.deletingLastPathComponent().appendingPathComponent("reasonix-cua-runtime")
        let stdin = Pipe(), stdout = Pipe()
        process.standardInput = stdin; process.standardOutput = stdout
        process.standardError = FileHandle.nullDevice
        input = stdin.fileHandleForWriting; output = stdout.fileHandleForReading
        try process.run()
    }
    @objc func clicked() { lastClickNanos = nowNanos(); count += 1; status.stringValue = "本地按钮计数：\(count)" }
    func sentryTick() {
        guard let directory = sentryDirectory else { return }
        let control = directory.appendingPathComponent("command")
        if let command = try? String(contentsOf: control, encoding: .utf8) {
            try? FileManager.default.removeItem(at: control)
            if command == "begin" {
                // Setup only. No activation, restoration or pointer changes
                // are allowed after the monitor begins.
                field.stringValue = ""
                window.makeKeyAndOrderFront(nil)
                NSApp.activate(ignoringOtherApps: true)
                window.makeFirstResponder(field)
                sentryFocusChanges = 0; sentryPointerChanges = 0; sentryKeyEvents = 0
                sentryBegin = Date(timeIntervalSinceNow: 0.4)
                status.stringValue = "后台并行验收：请在本窗口输入 reasonixparallel2026"
            } else if command == "end" {
                sentryMonitoring = false; sentryBegin = nil
            }
        }
        if let begin = sentryBegin, Date() >= begin {
            sentryBegin = nil
            sentryOrigin = NSEvent.mouseLocation
            sentryMonitoring = true
        }
        let ownFront = NSWorkspace.shared.frontmostApplication?.processIdentifier == getpid()
        if sentryMonitoring {
            // Events catch brief app activation; polling also catches a lost
            // foreground posture when no workspace notification arrives.
            if !ownFront && sentryFocusChanges == 0 { sentryFocusChanges = 1 }
            if NSEvent.mouseLocation != sentryOrigin && sentryPointerChanges == 0 { sentryPointerChanges = 1 }
        }
        let snapshot: [String:Any] = ["monitoring":sentryMonitoring,"own_frontmost":ownFront,
            "focus_changes":sentryFocusChanges,"pointer_changes":sentryPointerChanges,
            "key_events":sentryKeyEvents,"text":field.currentEditor()?.string ?? field.stringValue]
        if let data = try? JSONSerialization.data(withJSONObject:snapshot,options:[.sortedKeys]), data != sentryLast {
            try? data.write(to:directory.appendingPathComponent("state.json"),options:.atomic)
            sentryLast = data
        }
    }
    func call(_ request: [String:Any]) -> [String:Any] {
        exchange(request).body
    }
    private func exchange(_ request: [String:Any]) -> WireReply {
        sequence += 1
        let app = NSRunningApplication.current
        let target: [String:Any] = ["pid":app.processIdentifier,"name":"Reasonix Cua QA","bundle_id":Bundle.main.bundleIdentifier!,"launch_time":app.launchDate!.timeIntervalSince1970]
        let envelope: [String:Any] = ["protocol":1,"id":sequence,"source_fingerprint":sourceFingerprint,"request":request,"approved_target":target,"foreground_approved":request["delivery_mode"] as? String == "foreground"]
        let requestLine = try! JSONSerialization.data(withJSONObject: envelope) + Data([10])
        let sent = nowNanos()
        do { try input.write(contentsOf: requestLine) }
        catch { return WireReply(body: ["error":"worker input closed"]) }
        var newline = buffer.firstIndex(of: 10)
        while newline == nil && buffer.count <= 15 * 1024 * 1024 {
            let chunk = output.availableData
            if chunk.isEmpty { return WireReply(body: ["error":"worker ended"]) }
            let start = buffer.endIndex
            buffer.append(chunk)
            newline = buffer[start...].firstIndex(of: 10)
        }
        let received = nowNanos()
        guard let end = newline, buffer.distance(from: buffer.startIndex, to: end) <= 15 * 1024 * 1024 else {
            return WireReply(body: ["error":"worker reply exceeded limit"])
        }
        let line = buffer.prefix(upTo: end)
        defer { buffer.removeSubrange(...end) }
        let body = (try? JSONSerialization.jsonObject(with: line)) as? [String:Any]
        let decoded = nowNanos()
        guard let body, body["protocol"] as? Int == 1, body["id"] as? Int == sequence,
              body["driver"] as? String == "cua", body["source_fingerprint"] as? String == sourceFingerprint else {
            return WireReply(body: ["error":"invalid worker response identity"])
        }
        return WireReply(body: body, bytes: line.count, pipeNanos: received - sent, jsonNanos: decoded - received)
    }

    private func startLatency(_ runs: Int) {
        do { try startWorker() }
        catch { finishLatency(["ok":false,"stage":"worker_launch"]); return }
        latencyDeadline = Timer.scheduledTimer(withTimeInterval: 60, repeats: false) { _ in
            self.finishLatency(["ok":false,"stage":"deadline"])
        }
        // Let the own-window activation settle. No automatic refocus later.
        DispatchQueue.main.asyncAfter(deadline: .now() + .milliseconds(350)) {
            self.workerQueue.async { self.measureLatency(runs) }
        }
    }

    private func finishLatency(_ report: [String:Any]) {
        guard !latencyFinished else { return }
        latencyFinished = true
        latencyDeadline?.invalidate()
        writeLatencyReport(report)
        NSApp.terminate(nil)
    }

    private func measureLatency(_ runs: Int) {
        var samples: [[String:Double]] = []
        func fail(_ stage: String) {
            let completed = samples.count
            DispatchQueue.main.async { self.finishLatency(["ok":false,"stage":stage,"completed":completed]) }
        }
        func ready(_ expected: Int? = nil) -> Bool {
            DispatchQueue.main.sync {
                !latencyFinished && window.isKeyWindow && window.isVisible && !window.isMiniaturized
                    && (expected == nil || window.windowNumber == expected)
                    && NSWorkspace.shared.frontmostApplication?.processIdentifier == getpid()
            }
        }
        let permissions = exchange(["action":"status"])
        guard permissions.accepted, let state = permissions.body["result"] as? [String:Any],
              state["accessibility"] as? Bool == true, state["screen_recording"] as? Bool == true else {
            fail("worker_permissions_unavailable"); return
        }
        let windowID = DispatchQueue.main.sync { window.windowNumber }
        let observe: [String:Any] = ["action":"observe", "pid":getpid(), "window_id":windowID]
        var previousCapture: String?
        for attempt in 0...runs {
            guard ready(windowID) else { fail("fixture_not_frontmost"); return }
            let observationStarted = nowNanos()
            let observed = exchange(observe)
            guard observed.accepted, let state = observed.body["result"] as? [String:Any],
                  state["pid"] as? Int32 == getpid(), state["window_id"] as? Int == windowID else {
                fail("observe_fixture_identity_invalid"); return
            }
            guard let images = observed.body["images"] as? [[String:Any]], images.count == 1,
                  images[0]["mime_type"] as? String == "image/png",
                  let encoded = images[0]["data_base64"] as? String else {
                fail("observe_png_missing"); return
            }
            let validationStarted = nowNanos()
            guard encoded.utf8.count <= 5 * 1024 * 1024, let png = Data(base64Encoded: encoded),
                  let source = CGImageSourceCreateWithData(png as CFData, nil),
                  CGImageSourceGetType(source) as String? == "public.png",
                  let metadata = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString:Any],
                  let width = metadata[kCGImagePropertyPixelWidth] as? Int, width > 0,
                  let height = metadata[kCGImagePropertyPixelHeight] as? Int, height > 0 else {
                fail("observe_png_invalid"); return
            }
            let recognitionStarted = nowNanos()
            guard let point = latencyPoint(observed.body, width: width, height: height), point.capture != previousCapture else {
                fail("fixture_button_not_recognized"); return
            }
            previousCapture = point.capture
            let recognitionFinished = nowNanos()
            if attempt == 0 { continue } // Warm observation only; no warm-up input.
            guard ready(windowID) else { fail("fixture_not_frontmost"); return }
            let before = DispatchQueue.main.sync { count }
            let clickStarted = nowNanos()
            let click = exchange(["action":"click","pid":getpid(),"window_id":windowID,
                                  "capture_id":point.capture,"x":point.x,"y":point.y,"delivery_mode":"foreground"])
            guard click.accepted else { fail("click_refused_or_uncertain"); return }
            var readback = DispatchQueue.main.sync { (count, lastClickNanos) }
            let deadline = nowNanos() + 1_000_000_000
            while readback.0 == before && nowNanos() < deadline && ready(windowID) {
                Thread.sleep(forTimeInterval: 0.005)
                readback = DispatchQueue.main.sync { (count, lastClickNanos) }
            }
            guard readback.0 == before + 1, readback.1 >= clickStarted, ready(windowID) else {
                fail("click_not_independently_confirmed"); return
            }
            samples.append(["observe_worker_and_pipe_ms":milliseconds(observed.pipeNanos),
                            "observe_json_ms":milliseconds(observed.jsonNanos),
                            "observe_wire_bytes":Double(observed.bytes),
                            "png_bytes":Double(png.count),
                            "fixture_png_validation_ms":milliseconds(recognitionStarted - validationStarted),
                            "fixture_ax_label_lookup_ms":milliseconds(recognitionFinished - recognitionStarted),
                            "click_worker_and_pipe_ms":milliseconds(click.pipeNanos),
                            "click_json_ms":milliseconds(click.jsonNanos),
                            "click_to_fixture_callback_ms":milliseconds(readback.1 - clickStarted),
                            "observe_to_verified_click_ms":milliseconds(nowNanos() - observationStarted)])
        }
        let summary = samples[0].keys.reduce(into: [String:[String:Double]]()) { result, field in
            result[field] = latencyStats(samples.map { $0[field]! })
        }
        let report: [String:Any] = ["ok":true,"samples":samples,"summary":summary,
                                    "source_fingerprint":sourceFingerprint,
                                    "driver_version":permissions.body["version"] as? String ?? ""]
        DispatchQueue.main.async { self.finishLatency(report) }
    }
    func log(_ value: [String:Any]) {
        var small = value
        if let images = small["images"] as? [[String:Any]] { small["images"] = images.map { ["mime_type":$0["mime_type"] ?? "", "bytes":($0["data_base64"] as? String)?.count ?? 0] } }
        let data = try! JSONSerialization.data(withJSONObject: small, options: [.sortedKeys]) + Data([10])
        let path = "/private/tmp/reasonix-cua-qa-results.jsonl"
        if !FileManager.default.fileExists(atPath:path) { FileManager.default.createFile(atPath:path,contents:nil) }
        let handle = try! FileHandle(forWritingTo: URL(fileURLWithPath:path)); handle.seekToEndOfFile(); handle.write(data); try? handle.close()
    }
    func run(_ mode: String) {
        defer { DispatchQueue.main.async { self.busy = false } }
        if mode == "browser" || mode == "background" {
            let test = Process()
            let directory = Bundle.main.executableURL!.deletingLastPathComponent()
            test.executableURL = URL(fileURLWithPath:"/opt/homebrew/bin/python3")
            test.arguments = [Bundle.main.resourceURL!.appendingPathComponent("browser_acceptance.py").path,
                "--runtime",directory.appendingPathComponent("reasonix-cua-runtime").path,
                "--state-helper",directory.appendingPathComponent("browser-fixture-info").path,
                "--source-manifest",Bundle.main.resourceURL!.appendingPathComponent("upstream.json").path,
                "--output",directory.deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("browser-results").path,
                "--allow-local-input"]
            if mode == "background" {
                let directory = FileManager.default.temporaryDirectory.appendingPathComponent("reasonix-background-sentry-"+UUID().uuidString)
                do { try FileManager.default.createDirectory(at:directory,withIntermediateDirectories:true,attributes:[.posixPermissions:0o700]) }
                catch { log(["test_error":"could not create private sentry directory"]); return }
                DispatchQueue.main.sync { self.sentryDirectory = directory; self.sentryLast = Data() }
                test.arguments! += ["--background-only","--sentry-control",directory.path]
            }
            let pipe = Pipe(); test.standardOutput=pipe; test.standardError=pipe
            do {
                try test.run()
                let output = pipe.fileHandleForReading.readDataToEndOfFile()
                test.waitUntilExit()
                log(["browser_acceptance_exit":test.terminationStatus,"output":String(data:output,encoding:.utf8) ?? ""])
            } catch { log(["browser_acceptance_error":"\(error)"]) }
            return
        }
        if mode == "coordinates" || mode == "second-screen" {
            coordinateTest(second: mode == "second-screen"); return
        }
        if mode == "web" { webTest(); return }

        var base: [String:Any] = ["pid":getpid(),"window_id":DispatchQueue.main.sync { window.windowNumber }]
        base["action"] = "observe"
        let observed = call(base); log(observed)
        if mode == "observe" { return }
        let elements = (observed["result"] as? [String:Any])?["elements"] as? [[String:Any]] ?? []
        guard let token = elements.first(where: { ($0["label"] as? String) == "Cua 验收文本框" })?["element_token"] as? String else { log(["test_error":"native field token missing"]); return }
        var type = base; type["action"] = "type"; type["element_token"] = token; type["text"] = "Reasonix Cua 本地输入 123"
        log(call(type))
        let second = call(base); log(second)
        let refreshed = (second["result"] as? [String:Any])?["elements"] as? [[String:Any]] ?? []
        guard let buttonToken = refreshed.first(where: { ($0["label"] as? String) == "Cua 本地测试按钮" })?["element_token"] as? String else { log(["test_error":"native button token missing"]); return }
        var click = base; click["action"] = "click"; click["element_token"] = buttonToken
        log(call(click))
        log(call(base))
        let check = DispatchQueue.main.sync { ["field_value":field.stringValue,"click_count":count] as [String:Any] }
        log(["fixture_readback":check])
        DispatchQueue.main.async { self.status.stringValue = "测试结束：\(check)" }
    }
    func observation() -> [String:Any] {
        return call(["action":"observe","pid":getpid(),"window_id":DispatchQueue.main.sync { window.windowNumber }])
    }
    func rows(_ reply: [String:Any]) -> [[String:Any]] {
        return (reply["result"] as? [String:Any])?["elements"] as? [[String:Any]] ?? []
    }
    func coordinateTest(second: Bool) {
        if second {
            let moved = DispatchQueue.main.sync { () -> Bool in
                guard NSScreen.screens.count > 1 else { return false }
                let frame = NSScreen.screens[1].visibleFrame
                window.setFrameOrigin(NSPoint(x:frame.minX+80,y:frame.minY+80)); return true
            }
            if !moved { log(["test_error":"second display missing"]); return }
        }
        let state = observation(); log(state)
        guard let button = rows(state).first(where: { ($0["label"] as? String) == "Cua 本地测试按钮" }),
              let frame = button["screenshot_frame"] as? [String:Double],
              let capture = (state["result"] as? [String:Any])?["capture_id"] as? String,
              let x=frame["x"],let y=frame["y"],let w=frame["w"],let h=frame["h"] else { log(["test_error":"screenshot mapping missing"]); return }
        var action: [String:Any] = ["action":"click","pid":getpid(),"window_id":DispatchQueue.main.sync { window.windowNumber },"x":x+w/2,"y":y+h/2,"delivery_mode":"foreground"]
        action["capture_id"]=capture
        let before = DispatchQueue.main.sync { count }
        let clicked = call(action); log(clicked); log(observation())
        let after = DispatchQueue.main.sync { count }
        let accepted = clicked["is_error"] as? Bool == false
        log(["coordinate_readback":["second_screen":second,"before":before,"after":after,"passed":accepted && after==before+1]])
    }
    func webTest() {
        let state=observation(); log(state)
        guard let fieldToken=rows(state).first(where: { ($0["label"] as? String)=="网页测试文本" && ($0["role"] as? String)=="AXTextField" })?["element_token"] as? String else { log(["test_error":"web field missing"]); return }
        let win=DispatchQueue.main.sync { window.windowNumber }
        log(call(["action":"type","pid":getpid(),"window_id":win,"element_token":fieldToken,"text":"Cua 网页输入验证","delivery_mode":"foreground"]))
        let next=observation(); log(next)
        guard let button=rows(next).first(where: { ($0["label"] as? String)=="网页测试按钮" })?["element_token"] as? String else { log(["test_error":"web button missing"]); return }
        log(call(["action":"click","pid":getpid(),"window_id":win,"element_token":button,"delivery_mode":"foreground"]))
        log(observation())
        DispatchQueue.main.async { self.web.evaluateJavaScript("({value:document.querySelector('input').value,button:document.querySelector('button').textContent})") { result,error in self.log(["web_readback":result ?? "missing","error":error.map { "\($0)" } ?? ""]) } }
    }
    func applicationWillTerminate(_ notification: Notification) {
        if process?.isRunning == true { process.terminate() }
        input?.closeFile()
    }
}
let arguments = Array(CommandLine.arguments.dropFirst())
var latencyRuns: Int?
if arguments.contains(permissionStatusFlag) {
    guard arguments == [permissionStatusFlag], Bundle.main.bundleIdentifier == "io.reasonix.cua.qa" else {
        writeLatencyReport(["ok":false,"stage":"expected_qa_bundle_and_status_only"])
        exit(2)
    }
    let accessibility = AXIsProcessTrusted()
    let screenRecording = CGPreflightScreenCaptureAccess()
    let inputPosting = CGPreflightPostEventAccess()
    writeLatencyReport(["accessibility":accessibility,"screen_recording":screenRecording,"input_posting":inputPosting,
                        "ready":accessibility && screenRecording && inputPosting])
    exit(0)
}
if arguments.contains(latencyFlag) || arguments.contains(inputFlag) {
    guard arguments.count == 3, arguments[0] == latencyFlag,
          let runs = Int(arguments[1]), (1...10).contains(runs), arguments[2] == inputFlag,
          Bundle.main.bundleIdentifier == "io.reasonix.cua.qa" else {
        writeLatencyReport(["ok":false,"stage":"expected_qa_bundle_and_explicit_input_opt_in"])
        exit(2)
    }
    guard AXIsProcessTrusted(), CGPreflightScreenCaptureAccess(), CGPreflightPostEventAccess() else {
        writeLatencyReport(["ok":false,"stage":"fixture_permissions_unavailable"])
        exit(3)
    }
    latencyRuns = runs
}
let app = NSApplication.shared
app.setActivationPolicy(.regular)
let delegate = Fixture(); delegate.latencyRuns = latencyRuns; app.delegate = delegate
app.run()
