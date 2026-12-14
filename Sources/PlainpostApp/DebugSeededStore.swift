#if DEBUG
import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeSeeding
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostNodeTransport
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostUI
import PlainpostProtocolTypes

/// The per-process temporary directories of the seeded mode (`Plainpost-SeededHome-<pid>` and
/// `Plainpost-SeededStore-<pid>` under the temporary directory). The process removes its own when it
/// exits normally (`atexit`), and the next launch sweeps those of processes that are gone (a kill, a
/// crash, Xcode's stop), so they never pile up.
private enum SeededTemporaryDirectories {
    static let prefixes = ["Plainpost-SeededHome-", "Plainpost-SeededStore-"]

    static func directory(prefix: String, pid: Int32) -> URL {
        FileManager.default.temporaryDirectory.appendingPathComponent("\(prefix)\(pid)", isDirectory: true)
    }

    /// Removes the directories of dead processes. A live process (`kill(pid, 0)` succeeds, or is
    /// refused for permission) keeps its own.
    static func sweepStale() {
        let root = FileManager.default.temporaryDirectory
        guard let names = try? FileManager.default.contentsOfDirectory(atPath: root.path) else { return }
        for name in names {
            guard let prefix = prefixes.first(where: { name.hasPrefix($0) }),
                  let pid = Int32(name.dropFirst(prefix.count)), pid > 0 else { continue }
            if kill(pid, 0) == 0 || errno == EPERM { continue }
            try? FileManager.default.removeItem(at: root.appendingPathComponent(name, isDirectory: true))
        }
    }

    nonisolated(unsafe) private static var installed = false
    nonisolated(unsafe) private static var termination: DispatchSourceSignal?

    /// Removes this process's directories at a normal exit, and at `kill <pid>` (SIGTERM becomes an
    /// `exit`, so `atexit` runs). Once per process.
    static func removeAtExit() {
        guard !installed else { return }
        installed = true
        signal(SIGTERM, SIG_IGN)
        let terminate = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .main)
        terminate.setEventHandler { exit(0) }
        terminate.resume()
        termination = terminate
        atexit {
            let pid = ProcessInfo.processInfo.processIdentifier
            for prefix in SeededTemporaryDirectories.prefixes {
                try? FileManager.default.removeItem(at: SeededTemporaryDirectories.directory(prefix: prefix, pid: pid))
            }
        }
    }
}

/// `PLAINPOST_SEEDED_STORE=1`: the Debug Mac app over a fresh SQLite store in a temporary
/// directory, seeded with `DebugSeededMailFixture`, so the store-backed mailbox (split tabs,
/// the split library, Settings › Inbox, Get Me To Zero, sender overrides, ⌘K split commands)
/// can be seen and driven. No network, keychain, PlainpostService or XPC: the service is
/// `DebugSeededServiceClient`, in process. The installed app's store is never opened, and the
/// home directory is a temporary one (`isolateHome`), so Application Support is this run's.
///
/// The app's settings live in `UserDefaults.standard`, the bundle identifier's domain, so the
/// mode refuses to start under the installed app's identifier: `Scripts/run-mac-seeded-store.sh`
/// gives the Debug bundle its own (`debugBundleIdentifier`), and with it its own defaults.
@MainActor
enum PlainpostDebugSeededStore {
    static let environmentKey = "PLAINPOST_SEEDED_STORE"
    /// With `PLAINPOST_SEEDED_ONBOARDING=1` too, the window opens on onboarding's Welcome,
    /// as a fresh install does. The seeded accounts stay, so Add your email can continue.
    static let onboardingEnvironmentKey = "PLAINPOST_SEEDED_ONBOARDING"
    /// With `PLAINPOST_SEEDED_KEEP_ONBOARDING=1` too, a saved onboarding step survives a launch,
    /// to check that a relaunch resumes. With none saved, the launch starts as asked.
    static let keepOnboardingEnvironmentKey = "PLAINPOST_SEEDED_KEEP_ONBOARDING"
    /// `PLAINPOST_SEEDED_VOICE=download`, `denied` or `slow`: how dictation's stand-in behaves.
    static let voiceEnvironmentKey = "PLAINPOST_SEEDED_VOICE"
    /// With `PLAINPOST_SEEDED_DESIGN_KIT=1` too, the main window shows the design kit gallery
    /// (`DesignKitGallery`, every primitive in every role and state) instead of the mail.
    nonisolated static let designKitEnvironmentKey = "PLAINPOST_SEEDED_DESIGN_KIT"
    nonisolated static var opensDesignKit: Bool {
        ProcessInfo.processInfo.environment[designKitEnvironmentKey] == "1"
    }
    static let installedBundleIdentifier = "com.marynavdovenko.Plainpost"
    static let debugBundleIdentifier = "com.marynavdovenko.Plainpost.debug-seeded"

    enum Error: Swift.Error, Equatable {
        case invalidValue
        case conflictsWithMailboxUIAcceptance
        /// Under the installed app's bundle identifier its defaults would be this run's.
        case sharesTheInstalledAppsDefaults
    }

    static func resolve(
        environment: [String: String],
        bundleIdentifier: String?
    ) throws -> Bool {
        // The renamed bundle always runs seeded: relaunched without the flag (Reopen after a
        // crash, Finder), it would otherwise run the real app against the installed one's
        // service and store.
        guard let value = environment[environmentKey] else { return bundleIdentifier == debugBundleIdentifier }
        guard value == "1" else { throw Error.invalidValue }
        guard environment[PlainpostDebugMailboxUIAcceptance.environmentKey] == nil,
              environment[PlainpostDebugMailboxScrollProfile.environmentKey] == nil else {
            throw Error.conflictsWithMailboxUIAcceptance
        }
        guard let bundleIdentifier, bundleIdentifier != installedBundleIdentifier else {
            throw Error.sharesTheInstalledAppsDefaults
        }
        return true
    }

    /// The seeded bundle's own defaults: start as a fresh install does, even after an earlier
    /// seeded run finished onboarding (or at the step named); without the onboarding flag the
    /// seeded mail shows, whatever step an earlier run stopped at. Kept, saved keys stand.
    static func applyOnboardingKeys(environment: [String: String], defaults: UserDefaults) {
        if environment[keepOnboardingEnvironmentKey] == "1", defaults.string(forKey: OnboardingModel.stepKey) != nil {
            return
        }
        if let value = environment[onboardingEnvironmentKey],
           let step = value == "1" ? .welcome : OnboardingStep(rawValue: value) {
            defaults.removeObject(forKey: OnboardingModel.completedKey)
            defaults.set(step.rawValue, forKey: OnboardingModel.stepKey)
        } else {
            defaults.set(true, forKey: OnboardingModel.completedKey)
            defaults.removeObject(forKey: OnboardingModel.stepKey)
        }
    }

    /// Application Support (Ask Mail chats, caches, the instance lock) is the user's, whatever
    /// the bundle identifier: the process re-executes itself once with `CFFIXED_USER_HOME` set
    /// to a fresh temporary home, so every home-relative path is this run's own. Returns when
    /// the home is already isolated.
    static func isolateHome() {
        let environment = ProcessInfo.processInfo.environment
        let realHome = String(cString: getpwuid(getuid()).pointee.pw_dir)
        if let home = environment["CFFIXED_USER_HOME"], !home.isEmpty,
           URL(fileURLWithPath: home).standardized.path != URL(fileURLWithPath: realHome).standardized.path {
            return
        }
        let home = FileManager.default.temporaryDirectory.appendingPathComponent(
            "Plainpost-SeededHome-\(ProcessInfo.processInfo.processIdentifier)", isDirectory: true
        )
        try? FileManager.default.removeItem(at: home)
        try? FileManager.default.createDirectory(
            at: home.appendingPathComponent("Library/Application Support", isDirectory: true),
            withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700]
        )
        setenv("CFFIXED_USER_HOME", home.path, 1)
        setenv(environmentKey, "1", 1)
        guard let executable = Bundle.main.executablePath else {
            preconditionFailure("Plainpost Debug seeded store: no executable to re-launch")
        }
        var argv: [UnsafeMutablePointer<CChar>?] = CommandLine.arguments.map { strdup($0) } + [nil]
        execv(executable, &argv)
        preconditionFailure("Plainpost Debug seeded store: re-launch with an isolated home failed (errno \(errno))")
    }

    /// `PLAINPOST_SEEDED_STORE_DIR=<dir>`: the store lives there and outlives the run, so quitting and launching
    /// again reopens it (a relaunch check: a change made store first is still journaled and shown, client-runtime
    /// A5). The first run seeds it; later runs only open it. Without it every run seeds a fresh directory of its own.
    static let keptStoreEnvironmentKey = "PLAINPOST_SEEDED_STORE_DIR"

    /// A new 0700 directory for this process, its store seeded (or the kept one, reopened). Returns the store's URL.
    static func prepare(now: Date = Date(), environment: [String: String] = ProcessInfo.processInfo.environment) throws -> URL {
        SeededTemporaryDirectories.sweepStale()
        SeededTemporaryDirectories.removeAtExit()
        let kept = environment[keptStoreEnvironmentKey].flatMap { $0.isEmpty ? nil : URL(fileURLWithPath: $0, isDirectory: true) }
        let root = kept ?? FileManager.default.temporaryDirectory.appendingPathComponent(
            "Plainpost-SeededStore-\(ProcessInfo.processInfo.processIdentifier)", isDirectory: true
        )
        let databaseURL = root.appendingPathComponent("plainpost.sqlite")
        let reopens = kept != nil && FileManager.default.fileExists(atPath: databaseURL.path)
        if !reopens {
            try? FileManager.default.removeItem(at: root)
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
            try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: root.path)
        }
        let directory = PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL)
        if reopens {
            // The hand checks' key on a relaunch: the kept store takes the corpus now if an earlier run left it out,
            // before this run's writer core opens the store.
            if DebugHandCheckCorpus.isRequested(environment) {
                try seedThroughWriterCore(databaseURL: databaseURL, now: now) { try DebugSeededMailFixture.seedHandChecks(databaseURL: $0, now: $1) }
            }
            // A relaunch: the writer (the fixture's run) or the stand-in's seeding attach, as the first run left them.
            if let fixture = DebugSeededCoreMailFixture.fromEnvironment() {
                let coreMail = try DebugSeededCoreMail.start(fixture: fixture, coreDirectory: directory)
                coreMail.begin(databaseURL: databaseURL)
            } else {
                CoreStoreSeeding.debugApp = true
            }
            return databaseURL
        }
        if let fixture = DebugSeededCoreMailFixture.fromEnvironment() {
            // The mail fixture (`PLAINPOST_SEEDED_MAIL_FIXTURE=1`): this run stands in for the
            // service, so its core is the writer the service's would be, made before the store
            // (P4-f0), with its engine and writer (`DebugSeededCoreMail`). The seed, the fixture
            // account's setup and every later write of a moved table go through it.
            let coreMail = try DebugSeededCoreMail.start(fixture: fixture, coreDirectory: directory)
            // The decorative seed writes moved tables the core has no command for (the Work account's
            // mirror rows, its threads): a DEBUG seeding attach while it runs only (P4-f3). From then on
            // this run's stores attach the core's file read-only, as the apps' do.
            try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: now)
            try coreMail.setUpFixtureAccount(databaseURL: databaseURL, now: now)
            coreMail.begin(databaseURL: databaseURL)
            return databaseURL
        }
        // The core's file first, as the service's writer core makes it (P4-f0): the seed's store
        // attaches it, and its migrate splits the store (ImportPending + v109). While it seeds, the
        // writes the core owns go through this writer core (`CoreMailStoreWriter`), as the
        // service's would. This run's own core (`PlainpostAppCore.startSeeded`, a reader unless
        // the SMTP fixture is set) opens the file after. Its in-process service stand-in
        // (`DebugSeededServiceClient`) writes the store itself for every action, so this run's stores
        // seed for its whole life (a DEBUG seeding attach, P4-f3); the mail fixture's run doesn't.
        CoreStoreSeeding.debugApp = true
        try seedThroughWriterCore(databaseURL: databaseURL, now: now)
        return databaseURL
    }

    /// Seeds the store with a writer core of its own on `Core/` beside it, its `CoreMailStoreWriter` and
    /// `CoreMailStoreReader` installed while the seed runs (the seed's reads of moved tables go to it, P5-r0b),
    /// then closed. `seed` is the seed (tests watch it run).
    static func seedThroughWriterCore(
        databaseURL: URL, now: Date,
        seed: (URL, Date) throws -> Void = { try DebugSeededMailFixture.seed(databaseURL: $0, now: $1) }
    ) throws {
        let core = try PlainpostCore(configuration: .init(
            dataDirectory: PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL), role: .writer, debugHooks: true
        ))
        CoreMailStoreWriter.install(on: core)
        CoreMailStoreReader.install(on: core)
        defer {
            CoreMailStoreReader.uninstall(from: core)
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        try seed(databaseURL, now)
        // The seeded Node offers Remind Me and follow-ups (no Send Later): the core keeps that list, as a capability
        // read of a real Node's lane would, and the feature gate asks the core (CR-8).
        _ = try core.call(.debugSeedNodeFeatures(.init(
            nodeID: DebugSeededMailFixture.nodeID,
            features: [SyncNodeFeature.snooze.capability, SyncNodeFeature.followUp.capability]
        )))
    }
}

/// Two accounts' worth of realistic mail. "Personal" is a Direct account; "Work" is a Sync
/// Node account whose mail is in the store as the Node mirror writes it. Between them: people
/// and an invitation, newsletters with List-Unsubscribe, no-reply notifications (GitHub,
/// Linear), receipts and updates, a thread in each account the user wrote in, unread and
/// starred mail, mail older than a month (for Get Me To Zero), Sent, Archive and Trash, and
/// two Smart Inbox labels. With the default splits the Inbox divides as `expectedInbox` says.
enum DebugSeededMailFixture {
    static let personalAccountID = AccountID("seeded-personal")
    static let workAccountID = AccountID("seeded-work")
    static let personalEmail = EmailAddress("sam@rivera.example")
    static let workEmail = EmailAddress("sam@northwind.example")
    static let nodeID = "5eeded00-0000-4000-8000-000000000001"
    static let logicalMailboxID = String(repeating: "Q", count: 43)
    /// The mirror's UIDVALIDITY for every Work mailbox.
    static let nodeUIDValidity = 7
    static let clientsLabelID = "seeded-label-clients"
    static let familyLabelID = "seeded-label-family"

    /// Inbox conversations per default split, and how many have unread mail.
    static let expectedInbox: [InboxSplitID: (conversations: Int, unread: Int)] = [
        .important: (13, 8),
        InboxSplitID("notifications"): (10, 5),
        InboxSplitID("newsletters"): (9, 4),
        InboxSplitID("updates"): (8, 3),
    ]

    private static let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    struct Seed {
        enum Mailbox: String { case inbox = "INBOX", sent = "Sent", archive = "Archive", trash = "Trash" }
        let id: String
        let from: String
        let name: String?
        let subject: String
        let body: String
        let category: SmartCategory
        /// How long ago it was sent, in hours.
        let age: Double
        var seen = false
        var starred = false
        var mailbox = Mailbox.inbox
        var thread: String?
        var unsubscribe: String?
        var label: String?
        var to: String?

        static func days(_ days: Double) -> Double { days * 24 }
    }

    // MARK: - Personal (Direct)

    static let personal: [Seed] = [
        // People, and a thread the user wrote in.
        Seed(id: "plan-1", from: "maria.chen@studio.example", name: "Maria Chen", subject: "Kitchen plans: first draft",
             body: "Hi Sam,\n\nAttached is the first draft of the kitchen plan. Could you check the island measurements before Thursday?\n\nMaria",
             category: .personal, age: 50, seen: true, thread: "plan"),
        Seed(id: "plan-2", from: "sam@rivera.example", name: "Sam Rivera", subject: "Re: Kitchen plans: first draft",
             body: "Looks great. The island needs to lose 10 cm so the dishwasher opens.\n\n> Could you check the island measurements",
             category: .personal, age: 48, seen: true, mailbox: .sent, thread: "plan", to: "maria.chen@studio.example"),
        Seed(id: "plan-3", from: "maria.chen@studio.example", name: "Maria Chen", subject: "Re: Kitchen plans: first draft",
             body: "Good catch, updated. I'll bring printed copies on Thursday at 10:00.\n\nMaria",
             category: .personal, age: 3, thread: "plan"),
        Seed(id: "dinner", from: "tom@okafor.example", name: "Tom Okafor", subject: "Dinner on Saturday?",
             body: "Hey! Are you free Saturday evening? Thinking of the new Georgian place on Main St. 7pm?\n\nTom",
             category: .personal, age: 5),
        Seed(id: "photos", from: "ana.rivera@mail.example", name: "Ana Rivera", subject: "Photos from the weekend",
             body: "The good ones are in the shared album. The dog photobombed half of them.\n\nLove, Mum",
             category: .personal, age: 30, starred: true, label: familyLabelID),
        Seed(id: "appointment", from: "elena.rossi@clinic.example", name: "Dr. Elena Rossi", subject: "Your appointment is confirmed",
             body: "Dear Sam,\n\nYour appointment on Tuesday at 09:30 is confirmed. Please arrive 10 minutes early.\n\nDr. Rossi",
             category: .personal, age: 20, seen: true, starred: true),
        Seed(id: "invite", from: "calendar-notification@google.example", name: "Google Calendar",
             subject: "Invitation: Design review @ Fri 14:00 – 15:00 (Sam Rivera)",
             body: "Ana Rivera has invited you to Design review.\n\nFriday 14:00 – 15:00\nJoin with Meet",
             category: .invitation, age: 26),
        // Newsletters, each with List-Unsubscribe.
        Seed(id: "brief", from: "brief@news.example", name: "The Morning Brief",
             subject: "Tuesday: markets rally, a new comet, and what to cook tonight",
             body: "Markets rallied on Tuesday. A new comet is visible after dusk.", category: .newsletter, age: 8,
             unsubscribe: "news.example"),
        Seed(id: "producthunt", from: "hello@producthunt.example", name: "Product Hunt Daily", subject: "Top 5 launches today",
             body: "Five launches worth a look today.", category: .newsletter, age: 12, unsubscribe: "producthunt.example"),
        Seed(id: "figma", from: "no-reply@figma.example", name: "Figma", subject: "What’s new in Figma this month",
             body: "New features for teams this month.", category: .newsletter, age: 40, seen: true, unsubscribe: "figma.example"),
        Seed(id: "promo", from: "deals@shop.example", name: "Shop Example", subject: "🔥 25% off everything this weekend only",
             body: "Sale! Don’t miss out.", category: .newsletter, age: Seed.days(5), seen: true, unsubscribe: "shop.example"),
        // Notifications, from no-reply senders.
        Seed(id: "github-review", from: "notifications@github.example", name: "GitHub",
             subject: "[plainpost/app] Fix compact navigation (#412)",
             body: "@maria requested your review on this pull request.", category: .notification, age: 1),
        Seed(id: "parcel", from: "noreply@post.example", name: "Swiss Post", subject: "Parcel update: out for delivery",
             body: "Your parcel 99.00.123456.7890 is out for delivery today.", category: .notification, age: 2),
        Seed(id: "bank", from: "alerts@bank.example", name: "Bank of Example", subject: "Security alert: new sign-in",
             body: "We noticed a new sign-in to your account from Safari on macOS.", category: .security, age: 4),
        Seed(id: "vercel", from: "notifications@vercel.example", name: "Vercel", subject: "Deployment ready: plainpost-site",
             body: "Your deployment is ready.", category: .notification, age: 7, seen: true),
        // Receipts and updates.
        Seed(id: "order", from: "auto-confirm@amazon.example", name: "Amazon", subject: "Your order #114-2231 has shipped",
             body: "Your package with 2 items is on the way. Arriving Thursday.", category: .receipt, age: 15),
        Seed(id: "uber", from: "receipts@uber.example", name: "Uber Receipts", subject: "Your Thursday evening trip with Uber",
             body: "Total: CHF 23.40\nThanks for riding.", category: .receipt, age: 44, seen: true),
        Seed(id: "train", from: "tickets@sbb.example", name: "SBB", subject: "Your ticket: Zürich HB → Lausanne",
             body: "Your e-ticket for Friday 07:32 is attached.", category: .travel, age: Seed.days(3), seen: true),
        // Older than a month: what Get Me To Zero clears.
        Seed(id: "flat", from: "lena@flatshare.example", name: "Lena Vogt", subject: "Flat viewing on Saturday",
             body: "The viewing moved to 11:00. See you there!", category: .personal, age: Seed.days(62), seen: true),
        Seed(id: "weekly-read", from: "letters@weeklyread.example", name: "The Weekly Read", subject: "Issue 212: slow software",
             body: "This week: why slow software feels slower than it is.", category: .newsletter, age: Seed.days(90),
             seen: true, unsubscribe: "weeklyread.example"),
        Seed(id: "insurance", from: "billing@insure.example", name: "Insure Example", subject: "Your annual policy statement",
             body: "Your annual statement is ready to view.", category: .finance, age: Seed.days(120), seen: true),
        Seed(id: "github-old", from: "notifications@github.example", name: "GitHub",
             subject: "[plainpost/app] Release 0.9 published", body: "Release 0.9 is out.",
             category: .notification, age: Seed.days(35), seen: true),
        Seed(id: "promo-old", from: "deals@shop.example", name: "Shop Example", subject: "Summer sale ends tonight",
             body: "Last call.", category: .newsletter, age: Seed.days(70), unsubscribe: "shop.example"),
        // Elsewhere.
        Seed(id: "archived", from: "no-reply@figma.example", name: "Figma", subject: "Your weekly Figma digest",
             body: "This week in Figma.", category: .newsletter, age: Seed.days(8), seen: true, mailbox: .archive),
        Seed(id: "trashed", from: "deals@shop.example", name: "Shop Example", subject: "Last chance: 50% off",
             body: "Last chance.", category: .newsletter, age: Seed.days(12), seen: true, mailbox: .trash),
    ]

    // MARK: - Work (Sync Node)

    static let work: [Seed] = [
        Seed(id: "roadmap-1", from: "priya@northwind.example", name: "Priya Shah", subject: "Q4 roadmap review",
             body: "Hi all,\n\nThe Q4 roadmap draft is in the doc. Please leave comments by Wednesday.\n\nPriya",
             category: .personal, age: 6, seen: true, thread: "roadmap"),
        Seed(id: "roadmap-2", from: "sam@northwind.example", name: "Sam Rivera", subject: "Re: Q4 roadmap review",
             body: "Left comments on the sync section. The offline work should move to November.",
             category: .personal, age: 5, seen: true, mailbox: .sent, thread: "roadmap", to: "priya@northwind.example"),
        Seed(id: "roadmap-3", from: "priya@northwind.example", name: "Priya Shah", subject: "Re: Q4 roadmap review",
             body: "Agreed, moved it. Final version goes out Friday.", category: .personal, age: 1, thread: "roadmap"),
        // The newest is mine: Remind Me offers If no reply / Regardless here.
        Seed(id: "handoff-1", from: "jordan@acme.example", name: "Jordan Lee (Acme)", subject: "Handoff checklist",
             body: "Can you send the handoff checklist this week?", category: .personal, age: 4, seen: true, thread: "handoff"),
        Seed(id: "handoff-2", from: "sam@northwind.example", name: "Sam Rivera", subject: "Re: Handoff checklist",
             body: "Here it is. Let me know if anything is missing.", category: .personal, age: 2, seen: true, mailbox: .sent,
             thread: "handoff", to: "jordan@acme.example"),
        Seed(id: "offsite", from: "ops@northwind.example", name: "Northwind Ops", subject: "Offsite: hotel options",
             body: "Three hotels to pick from; vote by Monday.", category: .personal, age: 22, starred: true),
        Seed(id: "acme-sow", from: "jordan@acme.example", name: "Jordan Lee (Acme)", subject: "Signed SOW attached",
             body: "Hi Sam, the signed statement of work is attached. Looking forward to kicking off.", category: .personal,
             age: 9, label: clientsLabelID),
        Seed(id: "globex", from: "kim@globex.example", name: "Kim Park (Globex)", subject: "Follow-up on the pilot",
             body: "Could we get 30 minutes next week to go over the pilot numbers?", category: .personal, age: 28,
             seen: true, label: clientsLabelID),
        // A notification thread the user replied in: Important, by the written-in rule.
        Seed(id: "ratelimit-1", from: "notifications@github.example", name: "GitHub",
             subject: "[northwind/api] Add rate limiting (#88)", body: "@priya commented: Can we make the limit configurable?",
             category: .notification, age: 4, thread: "ratelimit"),
        Seed(id: "ratelimit-2", from: "sam@northwind.example", name: "Sam Rivera",
             subject: "Re: [northwind/api] Add rate limiting (#88)", body: "Yes, it reads RATE_LIMIT now.",
             category: .notification, age: 3, seen: true, mailbox: .sent, thread: "ratelimit",
             to: "reply@reply.github.example"),
        Seed(id: "ci", from: "notifications@github.example", name: "GitHub", subject: "[northwind/api] CI failed on main",
             body: "The build for 4f2a91c failed: 2 tests.", category: .notification, age: 0.5),
        Seed(id: "linear", from: "notifications@linear.example", name: "Linear", subject: "ENG-482 was assigned to you",
             body: "Priya assigned ENG-482: Sync stalls after sleep.", category: .notification, age: 2),
        Seed(id: "slack", from: "no-reply@slack.example", name: "Slack", subject: "New messages in #design",
             body: "You have 4 new messages in #design.", category: .notification, age: 5, seen: true),
        Seed(id: "pagerduty", from: "no-reply@pagerduty.example", name: "PagerDuty",
             subject: "Resolved: api-latency-p99 on northwind-prod", body: "The incident was resolved.",
             category: .system, age: 11, seen: true),
        Seed(id: "notion", from: "notify@notion.example", name: "Notion", subject: "Your weekly workspace digest",
             body: "12 pages changed this week.", category: .newsletter, age: 24, seen: true, unsubscribe: "notion.example"),
        Seed(id: "lenny", from: "lenny@substack.example", name: "Lenny’s Newsletter", subject: "How the best teams plan a quarter",
             body: "This week: planning rituals from 20 teams.", category: .newsletter, age: 48, unsubscribe: "substack.example"),
        Seed(id: "expense", from: "no-reply@expensify.example", name: "Expensify", subject: "Your expense report was approved",
             body: "Report “Berlin trip” (EUR 412.80) was approved.", category: .finance, age: Seed.days(3)),
        Seed(id: "flight", from: "booking@swiss.example", name: "SWISS", subject: "Check-in is open: ZRH → BER",
             body: "Your flight LX 974 leaves Thursday at 08:05.", category: .travel, age: 18),
        Seed(id: "zendesk", from: "support@vendor.example", name: "Vendor Support", subject: "Ticket #5521 has been solved",
             body: "Your request was marked solved.", category: .support, age: Seed.days(2), seen: true),
        // Older than a month.
        Seed(id: "contract", from: "legal@northwind.example", name: "Northwind Legal", subject: "Contract renewal",
             body: "The renewal is signed; nothing more needed from you.", category: .personal, age: Seed.days(75), seen: true),
        Seed(id: "welcome", from: "it@northwind.example", name: "Northwind IT", subject: "Welcome to Northwind",
             body: "Your account is ready.", category: .unknown, age: Seed.days(200), seen: true),
        Seed(id: "jira-old", from: "jira@northwind.example", name: "Jira", subject: "[NW-1203] Moved to Done",
             body: "NW-1203 moved to Done.", category: .notification, age: Seed.days(40), seen: true),
        Seed(id: "digest-old", from: "notify@notion.example", name: "Notion", subject: "Your weekly workspace digest",
             body: "3 pages changed this week.", category: .newsletter, age: Seed.days(45), seen: true, unsubscribe: "notion.example"),
        Seed(id: "archived", from: "priya@northwind.example", name: "Priya Shah", subject: "Q3 retro notes",
             body: "Notes from the retro.", category: .personal, age: Seed.days(20), seen: true, mailbox: .archive),
    ]

    /// Where a writer is installed for the core file the store attaches, the writes it routes go
    /// through the core (`PlainpostDebugSeededStore.prepare`).
    /// The hand-check corpus on a store an earlier run seeded (a kept `PLAINPOST_SEEDED_STORE_DIR`), when this run's
    /// `PLAINPOST_SEEDED_HAND_CHECKS=1` is the first to ask for it. A store that has it is left alone.
    static func seedHandChecks(databaseURL: URL, now: Date) throws {
        let wasSeeding = CoreStoreSeeding.debugApp
        CoreStoreSeeding.debugApp = true
        defer { CoreStoreSeeding.debugApp = wasSeeding }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        guard let account = store.accounts.first(where: { $0.id == personalAccountID }) else { return }
        try DebugHandCheckCorpus.seedIfNeeded(store: store, account: account, now: now)
    }

    static func seed(databaseURL: URL, now: Date, handChecks: Bool = DebugHandCheckCorpus.isRequested()) throws {
        // A DEBUG seeding attach while the seed runs (P4-f3): the decorative mail is written through
        // the store, including what the core has no command for.
        let wasSeeding = CoreStoreSeeding.debugApp
        CoreStoreSeeding.debugApp = true
        defer { CoreStoreSeeding.debugApp = wasSeeding }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let personalAccount = Account(
            id: personalAccountID, displayName: "Personal", email: personalEmail,
            imapHost: "imap.rivera.example", smtpHost: "smtp.rivera.example"
        )
        let workAccount = Account(
            id: workAccountID, displayName: "Work", email: workEmail,
            imapHost: "imap.northwind.example", smtpHost: "smtp.northwind.example"
        )
        for account in [personalAccount, workAccount] {
            try store.cacheAccountSetup(
                account: account,
                inbox: Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                               name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                source: try AccountMailSource(
                    accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                    logicalMailboxID: nil, providerIdentity: nil, generation: 1
                )
            )
            try store.cacheMailboxes([
                Mailbox(id: MailboxID("\(account.id.rawValue)-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
                Mailbox(id: MailboxID("\(account.id.rawValue)-archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
                Mailbox(id: MailboxID("\(account.id.rawValue)-trash"), accountID: account.id, name: "Trash", path: "Trash", specialUse: "\\Trash"),
                Mailbox(id: MailboxID("\(account.id.rawValue)-drafts"), accountID: account.id, name: "Drafts", path: "Drafts", specialUse: "\\Drafts"),
            ])
        }
        try store.saveMailLabel(.validated(
            id: clientsLabelID, title: "Clients", description: "Mail from client companies about projects and contracts.",
            isSmartInboxEnabled: true, scope: .allAccounts, createdAt: now, updatedAt: now
        ))
        try store.saveMailLabel(.validated(
            id: familyLabelID, title: "Family", description: "Mail from family members.",
            isSmartInboxEnabled: true, scope: .allAccounts, createdAt: now, updatedAt: now
        ))

        // One rule, so Settings › Rules & Labels has a row and Apply to Existing has mail to preview
        // (evaluated by the Go core, as every rule is).
        try store.saveMailRule(.validated(
            id: newsRuleID, name: "The Morning Brief", scope: .account(personalAccountID),
            conditions: [.init(id: "\(newsRuleID)-from", field: .from, operator: .domainIs, value: "news.example")],
            actions: [.skipInbox, .markAsRead], createdAt: now, updatedAt: now
        ))
        try seedDirect(personal + bulk(), account: personalAccount, store: store, now: now)
        // Both accounts finished their first sync long ago: no skeleton rows, no "Updating…".
        // A finished download keeps its phase, as a real sync leaves it.
        for path in ["INBOX", "Sent", "Archive", "Trash", "Drafts"] {
            try store.recordMailboxSyncProgress(
                accountID: personalAccountID, mailboxPath: path, phase: "recent-import",
                downloaded: 40, estimatedTotal: 40, complete: true, error: nil
            )
        }

        let direct = try store.mailSource(accountID: workAccountID)
        let node = try store.replaceMailSource(
            direct.nodeBacked(nodeID: nodeID, logicalMailboxID: logicalMailboxID, providerIdentity: workEmail.rawValue),
            expectedGeneration: direct.generation
        )
        guard let scope = NodeMirrorScope(source: node) else { throw PlainpostError.validationFailed("Seeded Node scope") }
        try seedMirrored(work, account: workAccount, scope: scope, store: store, now: now)
        try store.saveNodeMirrorAccountBootstrap(NodeMirrorAccountBootstrap(
            accountID: workAccountID, nodeID: nodeID, logicalMailboxID: logicalMailboxID,
            snapshotCursor: "", complete: true
        ))
        // The Node was last mirrored two minutes ago: the account page says "Synced 2 minutes ago".
        try store.recordNodeMirrorPassSucceeded(nodeID: nodeID, at: now.addingTimeInterval(-120))
        try seedListExtras(store: store, now: now)
        // One reminder that has come back: on top of Important, with its chip.
        if let returned = work.first(where: { $0.mailbox == .inbox && $0.thread == nil }) {
            let rfc = "<\(returned.id).\(workAccountID.rawValue)@seeded.example>"
            try store.applyReminderReturn(ReminderReturn(
                jobID: "seeded-reminder", mailboxID: logicalMailboxID, threadID: "", rfcMessageIDs: [rfc],
                subject: returned.subject, sender: returned.name ?? returned.from, returnedAt: now.addingTimeInterval(-300)
            ), accountID: workAccountID)
        }
        // The cutover's hand checks (`PLAINPOST_SEEDED_HAND_CHECKS=1`): lists past 200, a long conversation and a
        // second Sync Node, the same corpus the iPhone's realistic fixture seeds.
        if handChecks {
            try DebugHandCheckCorpus.seed(store: store, account: personalAccount, now: now)
        }
    }

    static let newsRuleID = "seeded-rule-news"
    static let receiptsLabelID = "seeded-label-receipts"
    static let travelLabelID = "seeded-label-travel"

    /// What the mail list's other states need: a conversation with several labels (two chips and
    /// "+1"; labels outside Smart Inbox, so the splits' counts hold), and drafts saved in the
    /// composer, one of them a Send that failed on the Sync Node (Not Sent).
    private static func seedListExtras(store: SQLiteMailStore, now: Date) throws {
        for (id, title) in [(receiptsLabelID, "Receipts"), (travelLabelID, "Travel")] {
            try store.saveMailLabel(.validated(
                id: id, title: title, description: "", isSmartInboxEnabled: false, scope: .allAccounts,
                createdAt: now, updatedAt: now
            ))
        }
        if let sow = work.first(where: { $0.id == "acme-sow" }) {
            let message = messageID(sow, account: workAccountID)
            for label in [receiptsLabelID, travelLabelID] { try store.addUserLabel(labelID: label, to: message, actor: actor) }
        }
        func draft(_ id: String, account: AccountID, from: EmailAddress, to: [String], names: [String: String],
                   subject: String, body: String) -> Draft {
            Draft(id: DraftID("drf_seeded_\(id)"), accountID: account, from: from, to: to.map { EmailAddress($0) }, cc: [], bcc: [],
                  subject: subject, bodyPlain: body, createdBy: actor.id, aiGenerated: false, sourceThreadID: nil,
                  recipientNames: names)
        }
        _ = try store.createDraft(draft(
            "dinner", account: personalAccountID, from: personalEmail, to: ["tom@mail.example"], names: ["tom@mail.example": "Tom Rivera"],
            subject: "Saturday dinner", body: "Saturday works. I'll book the table for 7."
        ), actor: actor)
        let failed = try store.createDraft(draft(
            "budget", account: workAccountID, from: workEmail, to: ["priya@northwind.example", "ops@northwind.example"],
            names: ["priya@northwind.example": "Priya Shah"], subject: "Offsite budget",
            body: "Here is the budget for the offsite, with the hotel we voted for."
        ), actor: actor)
        let operation = "00000000-0000-4000-8000-00000000c0de"
        _ = try store.journalMailIntent(operationID: operation, accountID: workAccountID, kind: .send, messageID: nil,
                                        draftID: failed.id, contentHash: failed.contentHash, now: now.addingTimeInterval(-600))
        _ = try store.beginMailIntentDispatch(operationID: operation, route: .node, now: now.addingTimeInterval(-600))
        _ = try store.recordMailIntentOutcome(operationID: operation, state: .failed, now: now.addingTimeInterval(-590))
        try seedApprovals(store: store)
    }

    /// Agent Approvals: a request waiting for review and one whose send failed, so the rows'
    /// icons, notes and names can be seen.
    private static func seedApprovals(store: SQLiteMailStore) throws {
        let agent = Actor(id: "seeded-agent", kind: .cli, displayName: "Inbox Helper",
                          permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true))
        func request(
            _ id: String, to: [String], bcc: [String] = [], names: [String: String], subject: String,
            body: String = "Hello, following up on this.", reason: String = "Review this"
        ) throws -> SendRequest {
            let draft = try store.createDraft(Draft(
                id: DraftID("drf_seeded_agent_\(id)"), accountID: workAccountID, from: workEmail, to: to.map { EmailAddress($0) },
                cc: [], bcc: bcc.map { EmailAddress($0) }, subject: subject, bodyPlain: body, createdBy: agent.id,
                aiGenerated: true, sourceThreadID: nil, recipientNames: names
            ), actor: agent)
            return try store.requestSend(draftID: draft.id, actor: agent, reason: reason)
        }
        _ = try request("quote", to: ["priya@northwind.example"], names: ["priya@northwind.example": "Priya Shah"],
                        subject: "Quote for the offsite",
                        body: """
                        Hi Priya,

                        Thanks for sending the venue options. The second one works best for us: 24 people, \
                        two nights, arriving Thursday 12 March.

                        Could you send a quote with breakfast included and the cancellation terms?

                        Best,
                        Mara
                        """,
                        reason: "Priya asked for headcount and dates in yesterday's thread; this replies with them.")
        _ = try request("board", to: ["board@northwind.example"], bcc: ["archive@northwind.example"],
                        names: ["board@northwind.example": "Board"], subject: "Q1 numbers before Thursday",
                        body: "Hi all,\n\nAttached summary to follow. Revenue is up 12% on Q4.\n\nMara",
                        reason: "Weekly board update you asked me to draft every Monday.")
        let failed = try request("invoice", to: ["billing@acme.example"], names: [:], subject: "Invoice 2041")
        // Shown failed where the store lets a request get there; pending otherwise.
        _ = try? store.updateSendRequest(id: failed.id, status: .approved, approvedBy: "local-user", approvedDraftHash: nil)
        _ = try? store.updateSendRequest(id: failed.id, status: .sending, approvedBy: "local-user", approvedDraftHash: nil)
        _ = try? store.updateSendRequest(id: failed.id, status: .failed, approvedBy: "local-user", approvedDraftHash: nil)
    }

    /// `PLAINPOST_SEEDED_BULK=<n>`: n more Personal messages, a few minutes apart and spread
    /// over the split tabs, for timing a long list. None without it, so the seeded counts hold.
    static func bulk(environment: [String: String] = ProcessInfo.processInfo.environment) -> [Seed] {
        guard let count = environment["PLAINPOST_SEEDED_BULK"].flatMap(Int.init), count > 0 else { return [] }
        let senders = [("Ada Lovelace", "ada@engines.example"), ("Linear", "notifications@linear.example"),
                       ("Stratechery", "email@stratechery.example"), ("Swiss Post", "noreply@post.example"),
                       ("Grace Hopper", "grace@navy.example"), ("Stripe", "receipts@stripe.example")]
        let categories: [SmartCategory] = [.personal, .notification, .newsletter, .receipt, .newsletter, .personal]
        return (0..<count).map { index in
            let sender = senders[index % senders.count]
            return Seed(
                id: "bulk-\(index)", from: sender.1, name: sender.0,
                subject: "Message \(index): an ordinary subject line about the week's plans",
                body: "A preview line long enough to fill the row, as most real mail has, number \(index).",
                category: categories[index % categories.count], age: 0.5 + Double(index) * 0.2,
                seen: index % 3 != 0, unsubscribe: categories[index % categories.count] == .newsletter ? "bulk.example" : nil
            )
        }
    }

    private static func summary(_ seed: Seed, account: Account, now: Date) -> (MessageSummary, IncomingMessageSearchMetadata) {
        let recipient = EmailAddress(seed.to ?? account.email.rawValue)
        let rfc = "<\(seed.id).\(account.id.rawValue)@seeded.example>"
        var message = MessageSummary(
            id: messageID(seed, account: account.id), threadID: seed.thread.map { threadID($0, account: account.id) },
            from: EmailAddress(seed.from), fromDisplayName: seed.name, subject: seed.subject, preview: seed.body,
            smartCategory: seed.category, labels: [], isSeen: seed.seen, mailboxPath: seed.mailbox.rawValue,
            isDeleted: false, body: seed.body, sentAt: now.addingTimeInterval(-seed.age * 3600), rfcMessageID: rfc, to: [recipient]
        )
        if let domain = seed.unsubscribe {
            message = message.withListUnsubscribe(ListUnsubscribe(
                httpsURL: URL(string: "https://\(domain)/unsubscribe?u=seeded"),
                mailto: URL(string: "mailto:unsubscribe@\(domain)"), oneClick: true
            ))
        }
        let metadata = IncomingMessageSearchMetadata(
            to: [recipient], cc: [], bcc: [], attachments: [], messageIdentifiers: [rfc]
        )
        return (message, metadata)
    }

    static func messageID(_ seed: Seed, account: AccountID) -> MessageID {
        MessageID("\(account.rawValue)-\(seed.id)")
    }

    private static func threadID(_ thread: String, account: AccountID) -> ThreadID {
        ThreadID("\(account.rawValue)-thread-\(thread)")
    }

    private static func cacheThreads(_ seeds: [Seed], account: Account, store: SQLiteMailStore) throws -> [String: MailThread] {
        var threads: [String: MailThread] = [:]
        for (key, members) in Dictionary(grouping: seeds.filter { $0.thread != nil }, by: { $0.thread! }) {
            let first = members[0]
            let thread = MailThread(
                id: threadID(key, account: account.id), accountID: account.id,
                subjectNormalized: first.subject.lowercased(),
                participantEmails: Array(Set(members.map { EmailAddress($0.from) } + [account.email]))
            )
            try store.cacheThread(thread)
            threads[key] = thread
        }
        return threads
    }

    private static func seedDirect(_ seeds: [Seed], account: Account, store: SQLiteMailStore, now: Date) throws {
        _ = try cacheThreads(seeds, account: account, store: store)
        let generation = try store.mailSource(accountID: account.id).generation
        var uids: [String: Int] = [:]
        for seed in seeds {
            let (message, metadata) = summary(seed, account: account, now: now)
            let uid = (uids[seed.mailbox.rawValue] ?? 0) + 1
            uids[seed.mailbox.rawValue] = uid
            _ = try store.commitIncomingMessage(
                message, metadata: metadata, accountID: account.id, mailboxPath: seed.mailbox.rawValue,
                uidValidity: 1, uid: uid, notificationEligible: false
            )
            if seed.starred {
                _ = try store.applyConfirmedMailboxAction(
                    .flag(true), membership: store.membership(for: message.id),
                    sourceSnapshot: .direct(generation: generation), actor: actor
                )
            }
            if let label = seed.label { try store.addUserLabel(labelID: label, to: message.id, actor: actor) }
        }
    }

    private static func seedMirrored(
        _ seeds: [Seed], account: Account, scope: NodeMirrorScope, store: SQLiteMailStore, now: Date
    ) throws {
        // The seeded thread rows; each summary carries its thread ID, which this DEBUG Swift writer stores.
        _ = try cacheThreads(seeds, account: account, store: store)
        var uids: [String: Int] = [:]
        for seed in seeds {
            let (message, metadata) = summary(seed, account: account, now: now)
            let uid = (uids[seed.mailbox.rawValue] ?? 0) + 1
            uids[seed.mailbox.rawValue] = uid
            let flags = (seed.seen ? ["seen"] : []) + (seed.starred ? ["flagged"] : [])
            _ = try store.commitMirroredMessage(
                message, metadata: metadata, scope: scope, nodeMessageID: "seeded-node-\(seed.id)",
                memberships: [MirroredMembership(
                    key: StableMessageKey(accountID: account.id, mailboxPath: seed.mailbox.rawValue,
                                          uidValidity: nodeUIDValidity, uid: uid),
                    flags: flags
                )],
                notification: .establishWatermark
            )
            if let label = seed.label { try store.addUserLabel(labelID: label, to: message.id, actor: actor) }
        }
    }
}

/// PlainpostService, in process, over the seeded store: mail actions change the store as the
/// service's would once the server (or the Sync Node) confirmed them, and everything else is
/// unavailable. A Direct account's change goes through `applyConfirmedMailboxAction`; a Sync
/// Node account's through the mirror (`syncMirroredMemberships`), as the Node's echo would.
///
/// To send for real, run the mail fixture (`DebugSeededCoreMail`): its account's sends go through
/// the core's engine, as the service's do.
actor DebugSeededServiceClient: PlainpostServiceClientProtocol, PlainpostCoreRequestChannel {
    private let store: SQLiteMailStore
    private let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
    /// The mail fixture's engine (`PLAINPOST_SEEDED_MAIL_FIXTURE=1`): the fixture account's mail
    /// operations run on it as the service's do.
    private let coreMail: DebugSeededCoreMail?
    /// UIDs for copies the Node "moved", clear of the seeded ones.
    private var nextNodeUID = 10_000

    init(databaseURL: URL, coreMail: DebugSeededCoreMail? = DebugSeededCoreMail.current) throws {
        store = try SQLiteMailStore(path: databaseURL.path)
        self.coreMail = coreMail
    }

    func syncDraftToServer(draftID: String, mailbox: String) async throws -> PlainpostDraftSyncResult {
        guard let coreMail, try coreMail.owns(draftID: DraftID(draftID), in: store) else {
            throw PlainpostServiceClientError.operationFailed
        }
        return try await CoreForegroundMail.syncDraftToServer(coreMail.engine.core, draftID: DraftID(draftID), mailbox: mailbox)
    }

    func status() async throws -> PlainpostVaultStatus {
        PlainpostVaultStatus(availability: .unlocked, matchingKeyItemCount: 1)
    }

    func unlock(reason: String) async throws {}
    func lock() async throws {}

    /// The seeded Node mirror: Sync now's pass ends at once, and every pass succeeds unless
    /// `PLAINPOST_SEEDED_NODE_UNREACHABLE=1`, which shows the Sync Node account unreachable.
    private var mirrorPasses = 0
    private var mirrorLastSucceededAt: Date?
    private let nodeUnreachable = ProcessInfo.processInfo.environment["PLAINPOST_SEEDED_NODE_UNREACHABLE"] == "1"

    func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        switch command {
        case .wakeMirror:
            mirrorPasses += 1
            if !nodeUnreachable { mirrorLastSucceededAt = Date() }
        case .mirrorStatus:
            break
        default:
            throw PlainpostServiceClientError.operationFailed
        }
        let state: DeviceNodeAccountState = nodeUnreachable ? .unreachable : .ready
        return PlainpostNodeAccountReply(mirror: PlainpostNodeMirrorStatus(
            passes: DeviceNodeMirrorPasses(inFlight: false, finished: mirrorPasses, lastSucceededAt: mirrorLastSucceededAt),
            states: [DebugSeededMailFixture.workAccountID: state]
        ))
    }

    func perform(_ operation: PlainpostForegroundOperation) async throws -> PlainpostForegroundOperationResult {
        if let coreMail, let result = try await coreMail.perform(operation, store: store) {
            return result
        }
        switch operation {
        case .delete(let payload): return .delete(try apply(payload.permanent ? .deletePermanently : .delete, payload))
        default:
            throw PlainpostServiceClientError.operationFailed
        }
    }

    private enum Action: Equatable {
        case archive, delete, deletePermanently, markRead, markUnread, flag, unflag
        case move(to: String)
    }

    // MARK: The core channel (client-runtime A5)

    /// A seeded change on the stand-in's journal: what Undo puts back.
    private struct SeededChange {
        let messageID: MessageID
        let action: Action
        /// The mailbox the change took the message from (a removal), or its star before (a flag).
        let from: String
        let wasFlagged: Bool
        let madeAt: Date
        let window: TimeInterval
        var undone = false
    }
    private var changes: [String: SeededChange] = [:]
    /// Each undo entry's changes: one for a `MailboxAction`, every target for a `PerformAction`.
    private var entries: [String: [String]] = [:]

    /// The app's store-first actions, their Undo and cancel (`PlainpostCoreRequestPolicy`'s admitted kinds): the
    /// fixture account's go to its writer core, as the service's would; the seeded accounts' are applied to the
    /// store at once, as if the server had confirmed them, and journaled here so Undo and cancel can take them back.
    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        guard submit, let request = try? PlainpostCoreRequestPolicy.admit(envelope, mode: .submit) else {
            throw PlainpostServiceClientError.invalidRequest
        }
        let response: CoreAPIV1.ResponseEnvelope
        do {
            response = .init(ok: true, result: try await answer(request))
        } catch let refusal as SeededRefusal {
            response = .init(ok: false, error: .init(code: refusal.code, message: refusal.message))
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            response = .init(ok: false, error: .init(code: code, message: message))
        }
        return try JSONEncoder().encode(response)
    }

    nonisolated func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        throw PlainpostServiceClientError.invalidRequest
    }

    private struct SeededRefusal: Error {
        let code: CoreAPIV1.CoreErrorCode
        let message: String
    }

    private func answer(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        switch request {
        case .mailboxAction(let action):
            if let coreMail, coreMail.owns(accountID: AccountID(action.accountID)) {
                let result = try await coreMail.engine.core.coreSubmit(request)
                coreMail.engine.catchUp()
                return result
            }
            return .mailIntentDispatch(try journal(action))
        case .performAction(let perform):
            // A person's action (agent-actions slice 9): the fixture account's messages go to its writer core.
            let ids = Self.targets(of: perform.action)
            if let coreMail, !ids.isEmpty,
               ids.allSatisfy({ coreMail.owns(accountID: store.accountID(forMessageID: MessageID($0))) }) {
                let result = try await coreMail.engine.core.coreSubmit(request)
                coreMail.engine.catchUp()
                return result
            }
            return .actionResult(try journal(perform, targets: ids))
        case .undo(let undo):
            if changes.values.isEmpty || !entries.keys.contains(undo.entryID), let coreMail {
                return try await coreMail.engine.core.coreSubmit(request)
            }
            guard let operationIDs = entries[undo.entryID], !operationIDs.isEmpty,
                  let first = operationIDs.first.flatMap({ changes[$0] }) else {
                throw SeededRefusal(code: .notFound, message: "No such undo entry.")
            }
            guard !first.undone else { throw SeededRefusal(code: .alreadyUndone, message: "Already undone.") }
            var steps: [CoreAPIV1.UndoStep] = []
            for operationID in operationIDs {
                guard let change = changes[operationID], !change.undone else { continue }
                let inWindow = Date().timeIntervalSince(change.madeAt) < change.window
                try takeBack(operationID)
                steps.append(.init(
                    operationID: operationID, undoneBy: inWindow ? .cancel : .inverse,
                    inverseOperationID: inWindow ? nil : UUID().uuidString.lowercased()
                ))
            }
            return .undoResult(.init(entryID: undo.entryID, steps: steps))
        case .cancelMailIntent(let cancel):
            guard let change = changes[cancel.operationID] else {
                if let coreMail { return try await coreMail.engine.core.coreSubmit(request) }
                throw SeededRefusal(code: .notCancellable, message: "Not cancellable.")
            }
            guard !change.undone, Date().timeIntervalSince(change.madeAt) < change.window else {
                throw SeededRefusal(code: .notCancellable, message: "Not cancellable.")
            }
            try takeBack(cancel.operationID)
            return .mailIntentDispatch(.init(operationID: cancel.operationID, state: .failed, outcome: .cancelled))
        default:
            throw PlainpostServiceClientError.invalidRequest
        }
    }

    private func journal(_ request: CoreAPIV1.MailboxAction) throws -> CoreAPIV1.MailIntentDispatch {
        let id = MessageID(request.messageID)
        let action: Action
        switch request.action {
        case .archive: action = .archive
        case .delete: action = .delete
        case .flag: action = .flag
        case .unflag: action = .unflag
        case .move, .markAsJunk, .markNotJunk:
            guard let destination = request.destination else { throw PlainpostServiceClientError.operationFailed }
            action = .move(to: destination)
        case .markRead, .markUnread, .deletePermanently:
            throw PlainpostServiceClientError.invalidRequest
        }
        let membership = try store.membership(for: id)
        let wasFlagged = (try? store.messageSummary(id: id))??.isFlagged ?? false
        let operationID = request.operationID ?? UUID().uuidString.lowercased()
        let result = try apply(action, PlainpostMailActionPayload(messageID: id.rawValue, archiveMailbox: request.destination))
        let window = TimeInterval(request.undoWindowMs ?? 0) / 1_000
        changes[operationID] = SeededChange(
            messageID: id, action: action, from: membership.mailboxPath, wasFlagged: wasFlagged, madeAt: Date(), window: window
        )
        var entryID: String?
        if request.undoTitle != nil {
            let entry = UUID().uuidString.lowercased()
            entries[entry] = [operationID]
            entryID = entry
        }
        return CoreAPIV1.MailIntentDispatch(
            operationID: operationID, route: .direct, state: .confirmed, outcome: .confirmed,
            mailboxPath: result.mailboxPath, notBefore: window > 0 ? Date().addingTimeInterval(window).timeIntervalSince1970 : nil,
            undoEntryID: entryID
        )
    }

    /// A person's `PerformAction` on the seeded accounts: each target applied at once, as if the server had confirmed it,
    /// and, for a placement or the star, journaled for Undo and cancel (one entry with its title). Labels and read state
    /// change the store at once, with no entry.
    private func journal(_ perform: CoreAPIV1.PerformAction, targets: [String]) throws -> CoreAPIV1.ActionResult {
        let window = TimeInterval(perform.undoWindowMs ?? 0) / 1_000
        let entry = perform.undoTitle.map { _ in UUID().uuidString.lowercased() }
        var results: [CoreAPIV1.ActionTargetResult] = []
        var journaled: [String] = []
        for raw in targets {
            let id = MessageID(raw)
            do {
                let action: Action
                switch perform.action {
                case .mailLabelAdd(let label):
                    try store.addUserLabel(labelID: label.labelID, to: id, actor: actor)
                    results.append(.init(id: raw, outcome: .done))
                    continue
                case .mailLabelRemove(let label):
                    try store.removeUserOrSmartInboxLabel(labelID: label.labelID, from: id, actor: actor)
                    results.append(.init(id: raw, outcome: .done))
                    continue
                case .mailMarkRead: action = .markRead
                case .mailMarkUnread: action = .markUnread
                case .mailArchive: action = .archive
                case .mailTrash: action = .delete
                case .mailFlag: action = .flag
                case .mailUnflag: action = .unflag
                case .mailMove(let move): action = .move(to: move.destination)
                case .mailUnarchive, .mailNotSpam: action = .move(to: "INBOX")
                case .mailSpam: action = .move(to: "Junk")
                }
                let membership = try store.membership(for: id)
                let wasFlagged = (try? store.messageSummary(id: id))??.isFlagged ?? false
                let destination: String? = if case .move(let to) = action { to } else { nil }
                let result = try apply(action, PlainpostMailActionPayload(messageID: raw, archiveMailbox: destination))
                guard action != .markRead, action != .markUnread else {
                    results.append(.init(id: raw, outcome: .done))
                    continue
                }
                let operationID = UUID().uuidString.lowercased()
                changes[operationID] = SeededChange(
                    messageID: id, action: action, from: membership.mailboxPath, wasFlagged: wasFlagged, madeAt: Date(),
                    window: window
                )
                journaled.append(operationID)
                results.append(.init(
                    id: raw, outcome: window > 0 ? .queued : .done, operationID: operationID, mailboxPath: result.mailboxPath
                ))
            } catch {
                results.append(.init(id: raw, outcome: .failed, failure: MailActionFailure.message(for: error)))
            }
        }
        if let entry, !journaled.isEmpty { entries[entry] = journaled }
        let changed = results.contains { $0.outcome == .done || $0.outcome == .queued }
        return CoreAPIV1.ActionResult(
            actionID: UUID().uuidString.lowercased(),
            status: !changed ? .failed : results.contains { $0.outcome == .failed } ? .partial : window > 0 ? .queued : .done,
            verdict: .allow, targets: results,
            undo: changed ? .init(
                kind: .inverse, actions: [], expiresAt: Date().addingTimeInterval(600).timeIntervalSince1970,
                undoEntryID: journaled.isEmpty ? nil : entry
            ) : nil,
            leavesAt: window > 0 ? Date().addingTimeInterval(window).timeIntervalSince1970 : nil, untrusted: false
        )
    }

    private static func targets(of action: MailActionsV1.Action) -> [String] {
        switch action {
        case .mailMarkRead(let a): a.messageIDs
        case .mailMarkUnread(let a): a.messageIDs
        case .mailFlag(let a): a.messageIDs
        case .mailUnflag(let a): a.messageIDs
        case .mailArchive(let a): a.messageIDs
        case .mailUnarchive(let a): a.messageIDs
        case .mailMove(let a): a.messageIDs
        case .mailTrash(let a): a.messageIDs
        case .mailSpam(let a): a.messageIDs
        case .mailNotSpam(let a): a.messageIDs
        case .mailLabelAdd(let a): a.messageIDs
        case .mailLabelRemove(let a): a.messageIDs
        }
    }

    /// Puts a seeded change back: the message to the mailbox it left, or its star as it was.
    private func takeBack(_ operationID: String) throws {
        guard let change = changes[operationID] else { return }
        let payload = PlainpostMailActionPayload(messageID: change.messageID.rawValue, archiveMailbox: change.from)
        switch change.action {
        case .flag, .unflag:
            _ = try apply(change.wasFlagged ? .flag : .unflag, payload)
        default:
            _ = try apply(.move(to: change.from), payload)
        }
        changes[operationID]?.undone = true
    }

    private func apply(_ action: Action, _ payload: PlainpostMailActionPayload) throws -> PlainpostMailActionSemanticResult {
        let id = MessageID(payload.messageID)
        // As the service does: a Node mirror moves memberships only, so its message's own path can
        // be behind, and the Node acts on the copy `membership(for:)` picks.
        let isNode = try store.accountID(forMessageID: id).map { try store.mailSource(accountID: $0).kind == .nodeBacked } ?? false
        let membership = isNode && payload.sourceMailbox == nil
            ? try store.membership(for: id)
            : try store.actionMembership(for: id, shownIn: payload.sourceMailbox)
        let source = try store.mailSource(accountID: membership.accountID)
        switch action {
        case .markRead, .markUnread:
            let message = try store.markSeen(id, seen: action == .markRead, actor: actor, schedulesDirectFlag: false)
            return PlainpostMailActionSemanticResult(messageID: id.rawValue, seen: message.isSeen, isDeleted: false)
        default:
            break
        }
        let destination: String?
        switch action {
        case .archive: destination = "Archive"
        case .delete: destination = "Trash"
        case .move(let to): destination = to
        default: destination = nil
        }
        if let destination, destination == membership.mailboxPath {
            // Already there: a Delete in Trash never erases, an Archive in Archive moves nothing.
            return PlainpostMailActionSemanticResult(
                messageID: id.rawValue, mailboxPath: destination, isDeleted: false,
                deleteOutcome: action == .delete ? .alreadyInTrash : nil
            )
        }
        if let scope = NodeMirrorScope(source: source) {
            guard action != .deletePermanently else {
                throw PlainpostServiceClientError.operationFailed
            }
            try applyMirrored(action, destination: destination, membership: membership, scope: scope, id: id)
        } else {
            let cache: ConfirmedMailboxCacheAction
            switch action {
            case .flag, .unflag: cache = .flag(action == .flag)
            case .delete: cache = .trash(to: "Trash", uidValidity: nil, uid: nil)
            case .deletePermanently: cache = .delete
            default: cache = .archive(to: destination ?? "Archive", uidValidity: nil, uid: nil)
            }
            _ = try store.applyConfirmedMailboxAction(
                cache, membership: membership, sourceSnapshot: .direct(generation: source.generation), actor: actor
            )
        }
        MailStoreChangeSignal.post(scope: .mailbox)
        let erased = action == .deletePermanently
        return PlainpostMailActionSemanticResult(
            messageID: id.rawValue, mailboxPath: erased ? nil : destination, isDeleted: erased,
            deleteOutcome: action == .delete ? .movedToTrash : erased ? .deletedPermanently : nil
        )
    }

    private func applyMirrored(
        _ action: Action, destination: String?, membership: MailboxMessageMembership,
        scope: NodeMirrorScope, id: MessageID
    ) throws {
        guard let nodeMessageID = try store.nodeMessageID(for: id),
              let message = try store.messageSummary(id: id) else {
            throw PlainpostError.notFound("Message not found.")
        }
        var flags = message.isSeen ? ["seen"] : []
        let flagged = action == .flag || (action != .unflag && message.isFlagged)
        if flagged { flags.append("flagged") }
        let key: StableMessageKey
        if let destination {
            nextNodeUID += 1
            key = StableMessageKey(accountID: scope.accountID, mailboxPath: destination,
                                   uidValidity: DebugSeededMailFixture.nodeUIDValidity, uid: nextNodeUID)
        } else {
            key = StableMessageKey(accountID: scope.accountID, mailboxPath: membership.mailboxPath,
                                   uidValidity: membership.uidValidity, uid: membership.uid)
        }
        try store.syncMirroredMemberships(
            scope: scope, nodeMessageID: nodeMessageID, memberships: [MirroredMembership(key: key, flags: flags)]
        )
    }
}
/// `PLAINPOST_SEEDED_MAIL_FIXTURE=1` with `PLAINPOST_MAIL_FIXTURE_IMAP_PORT`, `…_SMTP_PORT`,
/// `…_IMAP_ANCHOR` and `…_SMTP_ANCHOR` (base64 DER): `plainpost-ios-mail-fixture`'s implicit-TLS
/// IMAP and SMTP servers on loopback (`Scripts/run-mac-seeded-mail-fixture.sh` starts it and sets
/// these from its readiness file). `PLAINPOST_MAIL_FIXTURE_USER` and `…_PASSWORD` are optional (the
/// fixture's one user; it takes any password).
struct DebugSeededCoreMailFixture: Sendable, Equatable {
    static let environmentKey = "PLAINPOST_SEEDED_MAIL_FIXTURE"
    static let accountID = AccountID("seeded-fixture")

    let imapPort: UInt16
    let smtpPort: Int
    let imapAnchor: Data
    let smtpAnchor: Data
    let user: String
    let password: String

    static func isRequested(_ environment: [String: String] = ProcessInfo.processInfo.environment) -> Bool {
        environment[environmentKey] == "1"
    }

    /// Nil without the flag. With it, an incomplete configuration stops the launch: a seeded run
    /// that silently fell back to the stand-in service would look like a passing check.
    static func fromEnvironment(_ environment: [String: String] = ProcessInfo.processInfo.environment) -> DebugSeededCoreMailFixture? {
        guard isRequested(environment) else { return nil }
        guard let imapPort = environment["PLAINPOST_MAIL_FIXTURE_IMAP_PORT"].flatMap(UInt16.init),
              let smtpPort = environment["PLAINPOST_MAIL_FIXTURE_SMTP_PORT"].flatMap(Int.init),
              let imapAnchor = environment["PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR"].flatMap({ Data(base64Encoded: $0) }),
              let smtpAnchor = environment["PLAINPOST_MAIL_FIXTURE_SMTP_ANCHOR"].flatMap({ Data(base64Encoded: $0) })
        else {
            preconditionFailure("PLAINPOST_SEEDED_MAIL_FIXTURE=1 needs PLAINPOST_MAIL_FIXTURE_IMAP_PORT, _SMTP_PORT, _IMAP_ANCHOR and _SMTP_ANCHOR")
        }
        return DebugSeededCoreMailFixture(
            imapPort: imapPort, smtpPort: smtpPort, imapAnchor: imapAnchor, smtpAnchor: smtpAnchor,
            user: environment["PLAINPOST_MAIL_FIXTURE_USER"] ?? "reader@example.test",
            password: environment["PLAINPOST_MAIL_FIXTURE_PASSWORD"] ?? "seeded-fixture-password"
        )
    }

    /// The fixture's Direct account, "Fixture", as account setup stores it.
    var account: Account {
        Account(
            id: Self.accountID, displayName: "Fixture", email: EmailAddress(user), username: user, sentMailbox: "Sent",
            imapHost: "127.0.0.1", imapPort: imapPort, smtpHost: "127.0.0.1", smtpPort: smtpPort
        )
    }
}

/// The seeded app's mail on its own writer core (P4-f2, spec A5), as PlainpostService runs the
/// Mac's: the shared `CoreMailEngine` (`.tls` endpoints for the fixture, IDLE on, the service's
/// change-log consumer), whose init installs the core's `CoreMailStoreWriter`, so every store on
/// this run's file writes the moved tables through the core; the credentials in an in-memory vault
/// the core's SecretStore port reads. `DebugSeededServiceClient` hands it the fixture account's
/// mail operations (`perform`), which `CoreForegroundMail` maps exactly as the service does. The
/// seeded Personal and Work accounts keep the stand-in's paths: their servers don't exist.
final class DebugSeededCoreMail: @unchecked Sendable {
    /// Set once, at launch, before the window's runtime and service stand-in are made.
    nonisolated(unsafe) static var current: DebugSeededCoreMail?

    let engine: CoreMailEngine
    let fixture: DebugSeededCoreMailFixture
    private let vault: InMemoryCredentialVault

    init(engine: CoreMailEngine, fixture: DebugSeededCoreMailFixture, vault: InMemoryCredentialVault) {
        self.engine = engine
        self.fixture = fixture
        self.vault = vault
    }

    /// Opens this process's core as the writer (test anchors and Debug hooks on, IDLE on), trusts
    /// the fixture's certificates, installs the vault and makes the engine. `current` is set.
    @discardableResult
    static func start(fixture: DebugSeededCoreMailFixture, coreDirectory: URL) throws -> DebugSeededCoreMail {
        let core = try PlainpostCoreRuntime.startReportingFailure(
            dataDirectory: coreDirectory, role: .writer, allowTestAnchors: true, debugHooks: true, syncIdle: true
        ).get()
        // The seed, the fixture account's setup and the app read the moved tables through it (P5-r0b).
        CoreMailStoreReader.install(on: core)
        for anchor in [fixture.imapAnchor, fixture.smtpAnchor] {
            try core.debugTrustCertificate(der: anchor)
        }
        let accountID = DebugSeededCoreMailFixture.accountID
        let vault = InMemoryCredentialVault(records: [
            MailCredentialKeys.imapPassword(accountID): Data(fixture.password.utf8),
            MailCredentialKeys.smtpPassword(accountID): Data(fixture.password.utf8),
        ])
        PlainpostCoreRuntime.installCredentialVault(vault)
        // The fixture's TLS on loopback ports: the seeded registry row names it (CR-6).
        MailFixtureTransport.tlsOnLoopback = true
        // The service's consumer: this run is the Mac's one replayer, as the service is.
        let engine = CoreMailEngine(core: core, consumer: "mac-service")
        let coreMail = DebugSeededCoreMail(engine: engine, fixture: fixture, vault: vault)
        current = coreMail
        return coreMail
    }

    /// The fixture account, set up as account setup leaves a Direct password account: the account
    /// row, its Direct source and Inbox (`cacheAccountSetup`, which the installed writer sends to
    /// the core as `CacheAccountSetup`); the core's first sync finds its other mailboxes. Two send
    /// requests from an agent wait for review, so Agent Approvals has a fixture row to send and one
    /// to decline.
    func setUpFixtureAccount(databaseURL: URL, now: Date) throws {
        let store = try SQLiteMailStore(path: databaseURL.path)
        let account = fixture.account
        let id = account.id
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(id.rawValue)_inbox"), accountID: id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(
                accountID: id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        let agent = Actor(id: "seeded-agent", kind: .cli, displayName: "Inbox Helper",
                          permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true))
        for (key, subject, body) in [
            ("agent", "Re: Availability", "Tuesday works. 10:00 at the office?"),
            ("agent_decline", "Re: Availability (alternative)", "Could we do Wednesday instead?"),
        ] {
            let draft = try store.createDraft(Draft(
                id: DraftID("drf_seeded_fixture_\(key)"), accountID: id, from: account.email,
                to: [EmailAddress("alice@example.com")], cc: [], bcc: [], subject: subject,
                bodyPlain: body, createdBy: agent.id, aiGenerated: true,
                sourceThreadID: nil, recipientNames: ["alice@example.com": "Alice"]
            ), actor: agent)
            _ = try store.requestSend(draftID: draft.id, actor: agent, reason: "Alice asked about Tuesday; this answers.")
        }
    }

    /// Points the engine at the store (accounts, rules, events, replay) and runs the first sync, in
    /// the background, as the service's start does.
    func begin(databaseURL: URL) {
        let engine = engine
        Task.detached(priority: .userInitiated) {
            guard let store = try? SQLiteMailStore(path: databaseURL.path) else { return }
            await engine.prepare(store: store)
            engine.core.lifecycle(.foreground)
            do {
                try await engine.syncNow(accountID: DebugSeededCoreMailFixture.accountID, background: false)
            } catch {
                FileHandle.standardError.write(Data("Plainpost seeded mail fixture: first sync failed: \(error)\n".utf8))
            }
        }
    }

    func owns(accountID: AccountID?) -> Bool { accountID == DebugSeededCoreMailFixture.accountID }

    func owns(draftID: DraftID, in store: SQLiteMailStore) throws -> Bool {
        owns(accountID: (try? store.draft(id: draftID))?.accountID)
    }

    /// The fixture account's mail operations on the core, answered as the service answers them;
    /// nil for anything else (the stand-in's own paths take it).
    func perform(
        _ operation: PlainpostForegroundOperation, store: SQLiteMailStore
    ) async throws -> PlainpostForegroundOperationResult? {
        let core = engine.core
        if let (action, payload) = CoreForegroundMail.mailboxAction(for: operation) {
            guard owns(accountID: store.accountID(forMessageID: MessageID(payload.messageID))) else { return nil }
            let result = try await CoreForegroundMail.mailAction(core, store: store, action: action, payload: payload)
            engine.catchUp()
            switch operation {
            case .delete: return .delete(result)
            default: return nil
            }
        }
        switch operation {
        case .inboxSync(let input) where owns(accountID: input.accountID):
            return .inboxSync(try await CoreForegroundMail.sync(engine, store: store, input: input))
        case .historicalSync(let input) where owns(accountID: input.accountID):
            return .historicalSync(try await CoreForegroundMail.sync(engine, store: store, input: input))
        case .deliverDirectDraft(let input) where try owns(draftID: DraftID(input.draftID), in: store):
            let result = try await CoreForegroundMail.deliverStoredDraft(core, store: store, payload: input)
            engine.catchUp()
            return .deliverDirectDraft(result)
        case .approveSend(let input) where try ownsRequest(input.requestID, in: store):
            try await CoreForegroundMail.approve(store: store, input: input)
            engine.catchUp()
            return .approveSend
        case .denySend(let input) where try ownsRequest(input.requestID, in: store):
            try CoreForegroundMail.deny(store: store, input: input)
            engine.catchUp()
            return .denySend
        default:
            return nil
        }
    }

    private func ownsRequest(_ requestID: SendRequestID, in store: SQLiteMailStore) throws -> Bool {
        guard CoreForegroundMail.approvalRunsInCore(requestID, store: store),
              let request = try? store.sendRequest(id: requestID) else { return false }
        return try owns(draftID: request.draftID, in: store)
    }
}
#endif
