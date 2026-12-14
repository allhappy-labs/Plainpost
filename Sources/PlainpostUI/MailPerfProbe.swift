#if os(macOS)
import AppKit
import OSLog
import QuartzCore

/// Measures the two things that make the Mac mail list feel native or not, in any build:
/// how long a split tab takes to show its rows, and whether the list scrolls at the display's
/// refresh rate. Off unless `PLAINPOST_PERF_PROBE=1` is in the environment (or the
/// `PlainpostPerfProbe` default is on). Results go to the unified log, subsystem
/// `com.plainpost.performance`, category `probe`:
///
///     log stream --predicate 'subsystem == "com.plainpost.performance" AND category == "probe"'
///
/// While on, two distributed notifications run a benchmark in the open mail window:
/// `com.plainpost.performance.bench.tabs` (object: this process's id) steps through the split tabs, and
/// `com.plainpost.performance.bench.scroll` scrolls the list down and back up at a constant speed,
/// one step per display frame.
@MainActor
enum MailPerfProbe {
    static let isEnabled: Bool =
        ProcessInfo.processInfo.environment["PLAINPOST_PERF_PROBE"] == "1"
        || UserDefaults.standard.bool(forKey: "PlainpostPerfProbe")

    static let log = Logger(subsystem: "com.plainpost.performance", category: "probe")

    /// The open window's next split tab; set by the mail window while the probe is on.
    static var selectNextSplit: (() -> Void)?

    /// The list cells' work: how often and how long their roots are swapped and laid out.
    struct CellStats {
        var configures = 0, configureTime = 0.0, layouts = 0, layoutTime = 0.0, snapshots = 0, snapshotTime = 0.0, natives = 0, nativeTime = 0.0
        mutating func native(_ t: Double) { natives += 1; nativeTime += t }
        var painterLayouts = 0, painterTime = 0.0
        mutating func painterLayout(_ t: Double) { painterLayouts += 1; painterTime += t }
        mutating func configure(_ t: Double) { configures += 1; configureTime += t }
        mutating func snapshot(_ t: Double) { snapshots += 1; snapshotTime += t }
        mutating func layout(_ t: Double) { layouts += 1; layoutTime += t }
        var line: String {
            String(format: "live_configures=%d (%.1f ms) live_layouts=%d (%.1f ms) swiftui_pictures=%d (%.1f ms) native_pictures=%d (%.1f ms) painter_layouts=%d (%.1f ms)", configures, configureTime * 1000, layouts, layoutTime * 1000, snapshots, snapshotTime * 1000, natives, nativeTime * 1000, painterLayouts, painterTime * 1000)
        }
    }
    static var cellStats = CellStats()

    // MARK: Split tab switch

    private static var pendingSwitch: (split: String, start: CFTimeInterval)?
    private static var switchFrame: FrameWaiter?
    private static var switchCompletion: ((Double) -> Void)?

    /// A split tab was chosen: the clock starts at the input event that chose it, when there
    /// is one, else now.
    static func splitWillChange(to split: String) {
        guard isEnabled else { return }
        let now = CACurrentMediaTime()
        var start = now
        if let event = NSApp.currentEvent,
           [.keyDown, .leftMouseDown, .leftMouseUp].contains(event.type),
           now - event.timestamp < 1 {
            start = event.timestamp
        }
        pendingSwitch = (split, start)
        cellStats = CellStats()
    }

    /// The list's rows changed. The first change after a switch is the new split's rows; the
    /// switch ends with the first display frame after them.
    static func listRowsChanged() {
        guard isEnabled, let pending = pendingSwitch else { return }
        pendingSwitch = nil
        let rowsAt = CACurrentMediaTime()
        switchFrame = FrameWaiter { frameTime in
            let total = (frameTime - pending.start) * 1000
            let rows = (rowsAt - pending.start) * 1000
            log.notice("split_switch split=\(pending.split, privacy: .public) total_ms=\(total, format: .fixed(precision: 1), privacy: .public) rows_ms=\(rows, format: .fixed(precision: 1), privacy: .public) \(cellStats.line, privacy: .public)")
            switchFrame = nil
            switchCompletion?(total)
        }
    }

    // MARK: Benchmarks

    private static var observers: [NSObjectProtocol] = []

    static func installBenchmarks() {
        guard isEnabled, observers.isEmpty else { return }
        let center = DistributedNotificationCenter.default()
        // Addressed to this process only: another Plainpost with the probe on stays put.
        let pid = String(ProcessInfo.processInfo.processIdentifier)
        observers.append(center.addObserver(forName: .init("com.plainpost.performance.bench.tabs"), object: pid, queue: .main) { _ in
            MainActor.assumeIsolated { runTabBenchmark() }
        })
        observers.append(center.addObserver(forName: .init("com.plainpost.performance.bench.scroll"), object: pid, queue: .main) { note in
            let speed = (note.userInfo?["speed"] as? String).flatMap(Double.init) ?? 2400
            MainActor.assumeIsolated { runScrollBenchmark(speed: CGFloat(speed)) }
        })
        observers.append(center.addObserver(forName: .init("com.plainpost.performance.bench.hover"), object: pid, queue: .main) { note in
            let rests = (note.userInfo?["speed"] as? String) != "0"
            MainActor.assumeIsolated { runHoverBenchmark(rests: rests) }
        })
        log.notice("probe_ready")
    }

    private static func runTabBenchmark(switches: Int = 16) {
        guard let selectNextSplit else { log.notice("tabs_bench no_window"); return }
        var results: [Double] = []
        func step() {
            guard results.count < switches else {
                log.notice("tabs_bench \(summary(results), privacy: .public)")
                switchCompletion = nil
                return
            }
            switchCompletion = { total in
                results.append(total)
                // Let the list settle before the next switch, as a person would.
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { step() }
            }
            selectNextSplit()
            // A switch that never shows rows (an empty split, the same rows) times out.
            let count = results.count
            DispatchQueue.main.asyncAfter(deadline: .now() + 3) {
                guard results.count == count, switchCompletion != nil else { return }
                pendingSwitch = nil
                log.notice("split_switch timeout")
                results.append(3000)
                step()
            }
        }
        step()
    }

    private static var scrollRun: ScrollRun?

    private static func runScrollBenchmark(speed: CGFloat) {
        guard scrollRun == nil else { return }
        guard let scrollView = mailListScrollView() else { log.notice("scroll_bench no_list"); return }
        cellStats = CellStats()
        scrollRun = ScrollRun(scrollView: scrollView, speed: speed) { report in
            log.notice("scroll_bench \(report, privacy: .public) \(cellStats.line, privacy: .public)")
            scrollRun = nil
        }
    }

    /// Moves the pointer's row down the visible rows, one every 50 ms (a quick pass of the
    /// mouse), then rests on the last for the row to come to life, and reports what each
    /// change cost the main thread.
    private static func runHoverBenchmark(rests: Bool) {
        guard let scroll = mailListScrollView(), let table = scroll.documentView as? MacMailTableView,
              let controller = table.controller else { log.notice("hover_bench no_list"); return }
        let visible = table.rows(in: scroll.contentView.bounds)
        let rows = Array(visible.location..<min(visible.location + visible.length, controller.items.count)).prefix(12)
        var moves: [Double] = []
        func step(_ index: Int) {
            guard index < rows.count else {
                if !rests {
                    controller.hover(nil)
                    log.notice("hover_bench moves \(summary(moves), privacy: .public) no_rest")
                    return
                }
                // Rest: the row comes to life after its delay.
                let start = CACurrentMediaTime()
                cellStats = CellStats()
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) {
                    log.notice("hover_bench moves \(summary(moves), privacy: .public) rest \(cellStats.line, privacy: .public) elapsed=\(Int((CACurrentMediaTime() - start) * 1000))")
                    controller.hover(nil)
                }
                return
            }
            let start = CACurrentMediaTime()
            controller.hover(controller.items[rows[index]].id)
            table.displayIfNeeded()
            moves.append((CACurrentMediaTime() - start) * 1000)
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.05) { step(index + 1) }
        }
        step(0)
    }

    /// The mail list's scroll view: the tallest table in the key (or first visible) window.
    static func mailListScrollView() -> NSScrollView? {
        var best: NSScrollView?
        func visit(_ view: NSView) {
            if let scroll = view as? NSScrollView, scroll.documentView is NSTableView,
               (scroll.documentView?.frame.height ?? 0) > (best?.documentView?.frame.height ?? 0) {
                best = scroll
            }
            view.subviews.forEach(visit)
        }
        for window in NSApp.windows where window.isVisible {
            if let root = window.contentView { visit(root) }
        }
        return best
    }

    static func summary(_ values: [Double]) -> String {
        let sorted = values.sorted()
        guard !sorted.isEmpty else { return "n=0" }
        func pct(_ p: Double) -> Double { sorted[min(sorted.count - 1, Int((Double(sorted.count - 1) * p).rounded()))] }
        return String(format: "n=%d p50=%.1f p90=%.1f p99=%.1f max=%.1f", sorted.count, pct(0.5), pct(0.9), pct(0.99), sorted.last!)
    }
}

/// Calls back once when the change on its way has been committed and drawn: with the display
/// time of the next frame, or, if no frame comes within 100 ms (a covered window), when the
/// run loop finished the transaction that carries it.
@MainActor
private final class FrameWaiter: NSObject {
    private var link: CADisplayLink?
    private var observer: CFRunLoopObserver?
    private var committedAt: CFTimeInterval?
    private var finished = false
    private let done: (CFTimeInterval) -> Void

    init(done: @escaping (CFTimeInterval) -> Void) {
        self.done = done
        super.init()
        // Runs after Core Animation's commit, which is ordered before it.
        let observer = CFRunLoopObserverCreateWithHandler(nil, CFRunLoopActivity.beforeWaiting.rawValue, false, Int.max) { [weak self] _, _ in
            MainActor.assumeIsolated { self?.committed() }
        }
        CFRunLoopAddObserver(CFRunLoopGetMain(), observer, .commonModes)
        self.observer = observer
        if let screen = NSScreen.main {
            let link = screen.displayLink(target: self, selector: #selector(tick(_:)))
            link.add(to: .main, forMode: .common)
            self.link = link
        }
    }

    private func committed() {
        guard committedAt == nil else { return }
        committedAt = CACurrentMediaTime()
        if let observer { CFRunLoopRemoveObserver(CFRunLoopGetMain(), observer, .commonModes) }
        observer = nil
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.1) { [weak self] in
            guard let self, !finished, let committedAt else { return }
            finish(committedAt)
        }
    }

    @objc private func tick(_ link: CADisplayLink) {
        guard committedAt != nil else { return }
        finish(link.targetTimestamp)
    }

    private func finish(_ time: CFTimeInterval) {
        guard !finished else { return }
        finished = true
        link?.invalidate()
        link = nil
        done(time)
    }
}

/// Scrolls the list down and back up at a constant speed, one step every 1/60 s, and reports
/// how much main-thread work each step cost. A step whose work (layout, SwiftUI updates and
/// the Core Animation commit) passes one 60 Hz frame, 16.7 ms, is a dropped frame. Timed by
/// a timer and the run loop rather than the display, so it also measures a covered window.
@MainActor
private final class ScrollRun: NSObject {
    private let scrollView: NSScrollView
    private let report: (String) -> Void
    private var timer: Timer?
    private var observer: CFRunLoopObserver?
    private var activity: NSObjectProtocol?
    private var wokeAt: CFTimeInterval?
    private var busy: CFTimeInterval = 0
    private var frames: [Double] = []
    private var intervals: [Double] = []
    private var last: CFTimeInterval?
    private var direction: CGFloat = 1
    private var legs = 0
    private var legStart: CFTimeInterval = 0
    /// Points per second.
    private let speed: CGFloat
    private let legDuration: CFTimeInterval = 2.5
    private static let frame: CFTimeInterval = 1.0 / 60

    init(scrollView: NSScrollView, speed: CGFloat, report: @escaping (String) -> Void) {
        self.scrollView = scrollView
        self.speed = speed
        self.report = report
        super.init()
        activity = ProcessInfo.processInfo.beginActivity(options: [.userInitiated, .latencyCritical], reason: "Scroll benchmark")
        let observer = CFRunLoopObserverCreateWithHandler(
            nil, CFRunLoopActivity.afterWaiting.rawValue | CFRunLoopActivity.beforeWaiting.rawValue, true, Int.max
        ) { [weak self] _, activity in
            MainActor.assumeIsolated {
                guard let self else { return }
                let now = CACurrentMediaTime()
                if activity == .afterWaiting { self.wokeAt = now } else if let wokeAt = self.wokeAt { self.busy += now - wokeAt; self.wokeAt = nil }
            }
        }
        CFRunLoopAddObserver(CFRunLoopGetMain(), observer, .commonModes)
        self.observer = observer
        let timer = Timer(timeInterval: Self.frame, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated { self?.step() }
        }
        RunLoop.main.add(timer, forMode: .common)
        self.timer = timer
    }

    private func step() {
        let now = CACurrentMediaTime()
        guard let last else {
            last = now
            legStart = now
            busy = 0
            return
        }
        frames.append(busy)
        intervals.append(now - last)
        busy = 0
        let clip = scrollView.contentView
        let maxY = max(0, (scrollView.documentView?.frame.height ?? 0) - clip.bounds.height)
        var y = clip.bounds.origin.y + direction * speed * CGFloat(now - last)
        y = min(max(0, y), maxY)
        clip.scroll(to: NSPoint(x: clip.bounds.origin.x, y: y))
        scrollView.reflectScrolledClipView(clip)
        self.last = now
        if now - legStart >= legDuration || (direction > 0 && y >= maxY) || (direction < 0 && y <= 0) {
            legs += 1
            direction = -direction
            legStart = now
        }
        guard legs >= 4 else { return }
        timer?.invalidate()
        timer = nil
        if let observer { CFRunLoopRemoveObserver(CFRunLoopGetMain(), observer, .commonModes) }
        if let activity { ProcessInfo.processInfo.endActivity(activity) }
        finish(maxY: maxY)
    }

    private func finish(maxY: CGFloat) {
        let work = frames.map { $0 * 1000 }
        let over = work.filter { $0 > Self.frame * 1000 }
        let late = intervals.filter { $0 > Self.frame * 1.5 }
        let total = intervals.reduce(0, +)
        report(String(
            format: "speed=%.0f steps=%d over_budget=%d (%.1f%%) late_steps=%d late_ms_per_s=%.1f scroll_range=%.0f work_ms %@",
            speed, work.count, over.count, work.isEmpty ? 0 : Double(over.count) * 100 / Double(work.count), late.count,
            total > 0 ? late.reduce(0) { $0 + ($1 - Self.frame) } * 1000 / total : 0, maxY,
            MailPerfProbe.summary(work)
        ))
    }
}
#endif
