import Combine
import Foundation
import PlainpostCore

/// The Mac onboarding's steps, in order. `welcome`…`devices` are full-window pages; the
/// tutorial runs over the mail shell and Get Me To Zero is a sheet over it.
public enum OnboardingStep: String, CaseIterable, Sendable {
    case welcome, addEmail, ai, splits, sync, devices, tutorial, swipeTutorial, defaultMailApp, getMeToZero

    /// Every step but Add your email has Skip.
    public var isSkippable: Bool { self != .addEmail }

    /// Shown full-window instead of the mail shell.
    public var isPage: Bool {
        switch self {
        case .welcome, .addEmail, .ai, .splits, .sync, .devices, .swipeTutorial, .defaultMailApp: true
        case .tutorial, .getMeToZero: false
        }
    }

    /// The pages that show the step dots (Welcome has none).
    public static let dotSteps: [OnboardingStep] = OnboardingModel.macSteps.filter { $0.isPage && $0 != .welcome }
}

/// The onboarding state machine, one per app (`PlainpostApplicationModel.onboarding`), shared by
/// every main window. It holds the current step and keeps it in `UserDefaults`, so quitting
/// mid-way resumes where it stopped. Only one window shows the pages (`pageWindow`), so each
/// step's side effects run once; the others say setup continues in that window.
///
/// The gate: onboarding shows when it hasn't completed and there is no account yet or a step
/// was saved, except a saved Welcome with accounts, which is dropped: nobody adds one there. An
/// install that already has accounts and no saved step never sees it. After
/// onboarding, a Mac with no accounts left shows the Add your email page alone.
@MainActor
public final class OnboardingModel: ObservableObject {
    public static let stepKey = "Plainpost.onboarding.step"
    public static let completedKey = "Plainpost.onboarding.completed"
    public nonisolated static let macSteps: [OnboardingStep] = [.welcome, .addEmail, .ai, .splits, .sync, .devices, .tutorial, .getMeToZero]
    /// `devices` is the Notifications page here.
    /// The default mail step needs Apple's mail-client entitlement: without it Plainpost isn't in
    /// the system's list.
    public nonisolated static func iPhoneSteps(mailClientEntitled: Bool) -> [OnboardingStep] {
        [.welcome, .addEmail, .ai, .splits, .sync, .devices, .swipeTutorial] + (mailClientEntitled ? [.defaultMailApp] : []) + [.getMeToZero]
    }
    /// This device's order.
    public let steps: [OnboardingStep]

    /// Nil when not onboarding.
    @Published public private(set) var step: OnboardingStep?
    /// Every account is gone after onboarding, or after this session started with some: the Add
    /// your email page alone. Nothing is saved for it.
    @Published public private(set) var showsAddEmailOnly = false
    /// Whether an account exists, as of the last read (Continue on Add your email needs one).
    @Published public private(set) var accountsExist = false
    /// The window showing the pages; nil until a window attaches.
    @Published public private(set) var pageWindow: UUID?
    /// The window running the tour; nil until one claims it.
    @Published public private(set) var tourWindow: UUID?
    /// Replay the tour named the window to run it in (its `NSWindow.windowNumber`).
    private var requestedTourWindowNumber: Int?
    /// The accounts added on Add your email in this onboarding, in any window.
    public private(set) var addedAccountIDs: [AccountID] = []
    /// The AI step's model, kept here so another window continues with what was typed.
    private var aiStep: OnboardingAIModel?

    private let defaults: UserDefaults
    /// Throws when the accounts can't be read: that is never taken for "no accounts".
    private let hasAccounts: @MainActor () throws -> Bool
    /// This session had accounts when it passed the gate, or once onboarding ended: losing them
    /// all is then transient (a Node rebind) or a removal, never a fresh install.
    private var hadAccounts = false
    /// The Add your email page shows because the accounts went away: it goes when they're back.
    private var addEmailForLostAccounts = false

    /// The same read off the main thread, for the store signals; nil reads with `hasAccounts`.
    private let readAccountsInBackground: (@MainActor () async throws -> Bool)?
    /// The read a burst of store signals shares; nil when none is under way.
    private(set) var accountsCheck: Task<Void, Never>?
    /// A signal arrived since the running check began its read.
    private var accountsCheckPending = false

    public init(
        defaults: UserDefaults,
        hasAccounts: @escaping @MainActor () throws -> Bool,
        readAccountsInBackground: (@MainActor () async throws -> Bool)? = nil,
        steps: [OnboardingStep] = OnboardingModel.macSteps
    ) {
        self.steps = steps
        self.defaults = defaults
        self.hasAccounts = hasAccounts
        self.readAccountsInBackground = readAccountsInBackground
    }

    /// The window shows the onboarding pages instead of the mail shell.
    public var presentsPages: Bool { step?.isPage == true || showsAddEmailOnly || (step == .getMeToZero && usesSwipeTutorial) }
    /// The iPhone's order: its tour is a page, and Get Me To Zero ends the cover.
    private var usesSwipeTutorial: Bool { steps.contains(.swipeTutorial) }
    /// Replay the tour is under way: the tutorial, then Get Me To Zero, and nothing else.
    @Published public private(set) var isReplaying = false
    /// This runtime goes when an account is added (iPhone local setup: the account's runtime
    /// takes over).
    public var replacesRuntimeOnAccountAdded = false
    /// An account was added and its runtime isn't in yet: Add your email stays until it is, or
    /// the next page would start on the runtime about to go.
    @Published public private(set) var isRuntimeSwapPending = false
    private var runtimeSwapLimit: Task<Void, Never>?
    /// A swap that never comes (a route that failed) must not hold Continue for good.
    private static let runtimeSwapWait: Duration = .seconds(30)

    /// Add your email connected an account.
    public func accountAdded(_ id: AccountID) {
        if !addedAccountIDs.contains(id) { addedAccountIDs.append(id) }
        guard replacesRuntimeOnAccountAdded else { return }
        isRuntimeSwapPending = true
        runtimeSwapLimit?.cancel()
        runtimeSwapLimit = Task { [weak self] in
            try? await Task.sleep(for: Self.runtimeSwapWait)
            guard !Task.isCancelled else { return }
            self?.isRuntimeSwapPending = false
        }
    }

    /// A new runtime took over mid-way: the AI step is made again over its settings.
    public func runtimeReplaced() {
        aiStep = nil
        runtimeSwapEnded()
    }

    /// The new runtime is in, or isn't coming: Add your email can go on.
    public func runtimeSwapEnded() {
        runtimeSwapLimit?.cancel()
        runtimeSwapLimit = nil
        isRuntimeSwapPending = false
    }

    /// The AI step's model for whichever window shows it; made once per onboarding.
    public func aiModel(make: () -> OnboardingAIModel) -> OnboardingAIModel {
        if let aiStep { return aiStep }
        let model = make()
        aiStep = model
        return model
    }

    /// A main window appeared: the first one takes the pages.
    public func attach(window: UUID) {
        if pageWindow == nil { pageWindow = window }
    }

    /// The window closed: the pages are free for another window to take.
    public func detach(window: UUID) {
        if pageWindow == window { pageWindow = nil }
    }

    /// "Continue here" in another window: the pages move to it.
    public func movePages(to window: UUID) {
        pageWindow = window
    }

    /// This window shows the pages (another window with the pages shows a placeholder).
    public func showsPages(in window: UUID) -> Bool {
        presentsPages && pageWindow == window
    }

    /// Reads the accounts; nil when the read failed.
    private func readAccounts() -> Bool? {
        record(try? hasAccounts())
    }

    /// Keeps a read's answer; nil (a failed read) changes nothing.
    private func record(_ exist: Bool?) -> Bool? {
        guard let exist else { return nil }
        if accountsExist != exist { accountsExist = exist }
        if exist { hadAccounts = true }
        return exist
    }

    private var isCompleted: Bool { defaults.bool(forKey: Self.completedKey) }

    private var savedStep: OnboardingStep? {
        defaults.string(forKey: Self.stepKey).flatMap(OnboardingStep.init(rawValue:)).flatMap { steps.contains($0) ? $0 : nil }
    }

    /// Applies the gate. Safe to call again: it only starts what isn't showing yet.
    public func start() {
        guard step == nil, !showsAddEmailOnly else { return }
        let hadThem = hadAccounts
        // A failed read starts nothing and saves nothing; the next account change tries again.
        guard let accounts = readAccounts() else { return }
        if !accounts, hadThem {
            // A new runtime that reads no accounts in a session that had some: as when they go
            // away under a running one, never a fresh install.
            showsAddEmailOnly = true
            addEmailForLostAccounts = true
            return
        }
        if isCompleted {
            if !accounts {
                showsAddEmailOnly = true
            } else if let saved = savedStep, !saved.isPage || saved == .swipeTutorial {
                // A replayed tour that was quit mid-way.
                step = saved
                isReplaying = usesSwipeTutorial
            }
            return
        }
        if let saved = savedStep {
            if saved == .welcome, accounts {
                // Saved by a launch that read no accounts for a moment (a Node rebind): nobody
                // adds an account on Welcome, so the accounts are the owner's own.
                defaults.removeObject(forKey: Self.stepKey)
            } else {
                step = saved
            }
        } else if !accounts {
            move(to: .welcome)
        }
    }

    /// The next step, saved. After the last step onboarding finishes.
    public func advance() {
        if showsAddEmailOnly {
            guard !isRuntimeSwapPending else { return }
            showsAddEmailOnly = false
            addEmailForLostAccounts = false
            return
        }
        guard let step else { return }
        if isRuntimeSwapPending, step == .addEmail { return }
        if isReplaying, step == .swipeTutorial {
            move(to: .getMeToZero)
            return
        }
        guard let index = steps.firstIndex(of: step), index + 1 < steps.count else {
            finish()
            return
        }
        move(to: steps[index + 1])
    }

    public func skip() {
        guard step?.isSkippable == true else { return }
        if step == .getMeToZero { return getMeToZeroDismissed() }
        advance()
    }

    /// The previous page; never before Welcome and never out of the tour.
    public func back() {
        guard !isReplaying, let step, step.isPage, step != .welcome,
              let index = steps.firstIndex(of: step), index > 0 else { return }
        move(to: steps[index - 1])
    }

    public func finish() {
        isReplaying = false
        tourWindow = nil
        requestedTourWindowNumber = nil
        addedAccountIDs = []
        aiStep = nil
        defaults.set(true, forKey: Self.completedKey)
        defaults.removeObject(forKey: Self.stepKey)
        step = nil
        showsAddEmailOnly = false
        addEmailForLostAccounts = false
    }

    /// Replay the tour is offered with accounts, once onboarding is complete or on an install
    /// that never saved a step (its accounts came before onboarding), and with no step under
    /// way (a tour saved mid-way resumes as the step instead).
    public var canReplayTour: Bool {
        (isCompleted || savedStep == nil) && step == nil && !showsAddEmailOnly && accountsExist
    }

    /// Settings › General › Replay the tour: the tutorial, then Get Me To Zero. Onboarding
    /// stays completed. `windowNumber` is the mail window brought to the front for it, which
    /// runs the tour (nil: the first window that claims it). False when it isn't offered.
    @discardableResult
    public func replayTour(inWindowNumber windowNumber: Int? = nil) -> Bool {
        _ = readAccounts()
        guard canReplayTour else { return false }
        tourWindow = nil
        requestedTourWindowNumber = windowNumber
        // A quit mid-way resumes the tour, even on an install from before onboarding: never setup.
        defaults.set(true, forKey: Self.completedKey)
        isReplaying = usesSwipeTutorial
        move(to: usesSwipeTutorial ? .swipeTutorial : .tutorial)
        return true
    }

    /// The tour ended: after the recap, Get Me To Zero; Esc ends onboarding there.
    public func tourEnded(_ ending: TutorialEnding) {
        guard step == .tutorial else { return }
        switch ending {
        case .completed: move(to: .getMeToZero)
        case .ended: finish()
        }
    }

    /// Get Me To Zero's sheet closed (done or "Do this later"), or there was nothing to show it
    /// over: onboarding is complete.
    public func getMeToZeroDismissed() {
        guard step == .getMeToZero else { return }
        finish()
    }

    /// The tour runs in one main window: the first that claims it. Its other windows show the
    /// mail as usual.
    public func claimTour(window: UUID, windowNumber: Int? = nil) -> Bool {
        if tourWindow == nil {
            if let requested = requestedTourWindowNumber, requested != windowNumber { return false }
            tourWindow = window
            requestedTourWindowNumber = nil
        }
        return tourWindow == window
    }

    public func releaseTour(window: UUID) {
        if tourWindow == window { tourWindow = nil }
    }

    /// A store signal named the accounts. Every main window hears each one, so a burst shares
    /// one read, off the main thread when there is a background reader; a signal during the
    /// read reads again, so the last state wins.
    public func accountsMayHaveChanged() {
        accountsCheckPending = true
        guard accountsCheck == nil else { return }
        accountsCheck = Task { [weak self] in
            while let self, self.accountsCheckPending {
                self.accountsCheckPending = false
                let exist: Bool? = if let read = self.readAccountsInBackground {
                    try? await read()
                } else {
                    try? self.hasAccounts()
                }
                self.accountsChanged(read: exist)
            }
            self?.accountsCheck = nil
        }
    }

    /// The account list changed: with none left, the gate applies again.
    public func accountsChanged() {
        accountsChanged(read: try? hasAccounts())
    }

    private func accountsChanged(read exist: Bool?) {
        let hadThem = hadAccounts
        guard let accounts = record(exist) else { return }
        if accounts {
            if addEmailForLostAccounts {
                showsAddEmailOnly = false
                addEmailForLostAccounts = false
            }
            if step == .welcome {
                // Welcome was saved while the accounts read empty for a moment: it goes, and
                // nothing stays saved, so the next launch opens the Inbox.
                step = nil
                defaults.removeObject(forKey: Self.stepKey)
            }
            return
        }
        guard step == nil, !showsAddEmailOnly else { return }
        if hadThem || isCompleted {
            // Every account went away in a session that had some: Add your email alone, not
            // Welcome, and nothing saved, so a relaunch with the accounts back shows nothing.
            showsAddEmailOnly = true
            addEmailForLostAccounts = true
        } else {
            start()
        }
    }

    /// Join with a code finished: a joined Node's accounts count as accounts.
    public func joinedWithCode() {
        guard step == .addEmail || showsAddEmailOnly else { return }
        advance()
    }

    private func move(to next: OnboardingStep) {
        step = next
        defaults.set(next.rawValue, forKey: Self.stepKey)
    }
}
