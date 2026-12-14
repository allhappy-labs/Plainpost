import Combine
import PlainpostCore
import SwiftUI

/// The "Done · Undo" toast's words, on both apps: what the ledger's newest entry with a toast did (`UndoLedger.toast`:
/// a mail action, for a batch how many it covers; a label change, a sender move or a discarded draft).
struct MailUndoToastModel: Hashable {
    /// The toast's identifier.
    static let identifier = "mail.toast.undo"
    /// The Undo button's identifier: the Mac's `mail.toast.undo.button`, the iPhone's `mailbox.undo`.
    static var buttonIdentifier: String {
        #if os(macOS)
        "\(identifier).button"
        #else
        "mailbox.undo"
        #endif
    }

    /// "Done", "Muted", "Moved to Trash", "Marked as spam", "Moved to Work", "Not done"; "12 Done" for a batch.
    let title: String
    /// How long the toast shows: the action's undo window.
    var lifetime: Duration = ToastTiming.standard

    var announcement: String { "\(title). Undo available." }

    /// `folderName` names a move's destination; without it, the path's last component does.
    /// `notDone` is a move back to the Inbox that the user asked for as Not done. A batch's count
    /// is formatted for `locale`: "1,240 Done".
    static func make(
        action: InboxMailAction, count: Int, folderName: String?, notDone: Bool = false, locale: Locale = .current
    ) -> MailUndoToastModel {
        let batch = count > 1 ? count.formatted(.number.locale(locale)) : nil
        let title: String
        if notDone {
            title = batch.map { "\($0) Not done" } ?? "Not done"
        } else {
            switch action {
            case .archive:
                title = batch.map { "\($0) Done" } ?? "Done"
            case .delete, .deletePermanently:
                title = batch.map { "Moved \($0) to Trash" } ?? "Moved to Trash"
            case .markAsJunk:
                title = batch.map { "Marked \($0) as spam" } ?? "Marked as spam"
            case .markNotJunk:
                title = batch.map { "Moved \($0) to Inbox" } ?? "Moved to Inbox"
            case .move(let path):
                let name = folderName ?? path.split(separator: "/").last.map(String.init) ?? path
                title = batch.map { "Moved \($0) to \(name)" } ?? "Moved to \(name)"
            case .markRead, .markUnread, .flag, .unflag:
                title = action.statusMessage
            }
        }
        return MailUndoToastModel(title: title)
    }
}

/// Every toast a mail window shows, as the window's one slot shows it (`PlainpostToastPresenter`), on both apps:
/// what each feature's toast says, its action, and what its source does when it goes. Undo is always "Undo".
@MainActor
enum MailToasts {
    /// The ledger's toast: a mail action, a label change, a sender move or a discarded draft. Undo undoes that entry;
    /// going only hides it (the entry stays on the stack, so ⌘Z still undoes it).
    static func ledger(_ toast: UndoLedger.Toast, ledger: UndoLedger) -> PlainpostToastItem {
        PlainpostToastItem(
            id: "ledger:\(toast.id)", message: toast.model.title,
            action: PlainpostToastAction(
                "Undo", identifier: toast.buttonIdentifier ?? MailUndoToastModel.buttonIdentifier, help: "Undo (⌘Z)"
            ) { ledger.undo(toast.id) },
            identifier: MailUndoToastModel.identifier,
            announcement: toast.model.announcement,
            lifetime: .fixed(toast.model.lifetime),
            onEnd: { [weak ledger] _ in ledger?.dismissToast(toast.id) }
        )
    }

    /// "Muted sender@x.com · Undo". A newer toast in its place leaves its ⌘Z for the rest of its window.
    static func mute(_ toast: MuteToast, controller: MuteController) -> PlainpostToastItem {
        PlainpostToastItem(
            id: "mute:\(toast.id)", message: toast.title,
            action: PlainpostToastAction("Undo", identifier: "mute.undo") {
                Task { await controller.undoMute(ruleID: toast.ruleID) }
            },
            messageIdentifier: "mute.toast",
            onEnd: { [weak controller] ending in
                guard let controller, controller.toast?.id == toast.id else { return }
                controller.dismissToast(keepingUndo: ending == .replaced)
            }
        )
    }

    /// "Blocked sender@x.com · Undo". It goes when its moves start (the controller withdraws it); a newer toast in its
    /// place leaves the block undoable with ⌘Z until then.
    static func block(_ toast: BlockToast, controller: BlockSenderController) -> PlainpostToastItem {
        PlainpostToastItem(
            id: "block:\(toast.id)", message: toast.title,
            action: PlainpostToastAction("Undo", identifier: "block.undo") { controller.undo() },
            messageIdentifier: "block.toast",
            lifetime: .fixed(.seconds(max(0, toast.expiresAt.timeIntervalSinceNow))),
            onEnd: { [weak controller] ending in
                guard ending != .replaced, let controller, controller.toast?.id == toast.id else { return }
                controller.dismissToast()
            }
        )
    }

    /// "Unsubscribed from news@shop.com", a sender move's status, or a failure with Open link.
    static func unsubscribe(_ toast: UnsubscribeToast, controller: UnsubscribeController) -> PlainpostToastItem {
        PlainpostToastItem(
            id: "unsubscribe:\(toast.id)", message: toast.title,
            action: toast.openURL == nil ? nil : PlainpostToastAction("Open link", identifier: "unsubscribe.openLink") {
                controller.openFailedLink()
            },
            // Shared with Move to Important / Move to Split's status line.
            messageIdentifier: "mail.statusToast",
            onEnd: { [weak controller] _ in
                guard let controller, controller.toast?.id == toast.id else { return }
                controller.dismissToast()
            }
        )
    }

    /// "Scheduled for Mon 09:00 · Undo", "Reminder set for … · Undo", and their failures (`identifier`:
    /// `scheduled.toast`, `snooze.toast`, `remindMe.toast`; Undo is `<identifier>.undo`, Retry `<identifier>.retry`).
    static func notice(
        _ notice: ScheduledMailNotice, id: UUID? = nil, identifier: String, undo: @escaping () -> Void,
        retry: (() -> Void)? = nil, dismiss: @escaping @MainActor () -> Void
    ) -> PlainpostToastItem {
        let action: PlainpostToastAction? = if notice.undo != nil {
            PlainpostToastAction("Undo", identifier: "\(identifier).undo", action: undo)
        } else if let retry {
            PlainpostToastAction("Retry", identifier: "\(identifier).retry", action: retry)
        } else {
            nil
        }
        return PlainpostToastItem(
            id: "\(identifier):\(id ?? notice.id)", message: notice.title, action: action, identifier: identifier,
            // A failure is a sentence, read whole.
            lineLimit: notice.undo == nil ? 3 : 1,
            onEnd: { _ in dismiss() }
        )
    }

    static func scheduled(_ notice: ScheduledMailNotice, model: ScheduledMailModel) -> PlainpostToastItem {
        Self.notice(notice, identifier: "scheduled.toast", undo: { Task { await model.undo(notice) } }) { [weak model] in
            if model?.notice?.id == notice.id { model?.dismissNotice() }
        }
    }

    static func snoozed(_ notice: ScheduledMailNotice, model: SnoozedMailModel) -> PlainpostToastItem {
        Self.notice(notice, identifier: "snooze.toast", undo: { Task { await model.undo(notice) } }) { [weak model] in
            if model?.notice?.id == notice.id { model?.dismissNotice() }
        }
    }

    /// The Remind Me routes that are only a toast, with Retry when the check failed.
    static func needsSync(_ toast: NeedsPlainpostSyncModel.Toast, model: NeedsPlainpostSyncModel) -> PlainpostToastItem {
        Self.notice(
            ScheduledMailNotice(title: toast.title, undo: nil), id: toast.id, identifier: "remindMe.toast", undo: {},
            retry: toast.offersRetry ? { model.retry() } : nil
        ) { [weak model] in
            if model?.toast?.id == toast.id { model?.dismissToast() }
        }
    }

    /// Undo Send: "Sending in 7s · Undo" while it can be taken back, then only what needs the user: a send that failed,
    /// is uncertain, went late or couldn't be undone. A send going out or gone as expected ("Sending…", "Sent", "Queued
    /// for Plainpost Sync") is no toast; the header's indicator spins while it goes (`MailSyncIndicator`). It stays
    /// until the coordinator moves on; a newer toast covers it only until that one goes.
    static func undoSend(
        _ state: UndoSendSnackbarState, batch: UndoSendBatchSummary?, open: @escaping @MainActor (ComposeRequest) -> Void
    ) -> PlainpostToastItem? {
        guard UndoSendToast.isShown(state) else { return nil }
        let id = "undoSend:\(UndoSendToast.key(state))"
        let message = batch?.message(for: state) ?? UndoSendToast.message(for: state)
        switch state {
        case let .pending(_, deadline):
            let count = batch?.total ?? 1
            return PlainpostToastItem(
                id: id, message: UndoSendPendingPresentation(deadline: deadline, date: .now, count: count).message,
                countdown: .init(start: UndoSendToast.timelineStart(deadline: deadline)) { date in
                    let presentation = UndoSendPendingPresentation(deadline: deadline, date: date, count: count)
                    return (presentation.message, presentation.actionTitle != nil)
                },
                action: PlainpostToastAction("Undo", identifier: "composer.send-status.undo", help: "Undo Send (⌘Z)") {
                    open(.undoLatestSend)
                },
                identifier: "composer.send-status.pending",
                announcement: UndoSendPendingPresentation(deadline: deadline, date: .now, count: count).message + ". Undo available.",
                lifetime: .sticky
            )
        case .failed:
            return PlainpostToastItem(
                id: id, message: message,
                action: PlainpostToastAction("Open Draft", identifier: "composer.send-status.openDraft") {
                    open(.restoreFailedSend)
                },
                identifier: "composer.send-status.failed", lineLimit: 3, lifetime: .sticky
            )
        default:
            return PlainpostToastItem(
                id: id, message: message, identifier: UndoSendToast.identifier(for: state), lineLimit: 3, lifetime: .sticky
            )
        }
    }

    /// Dictated words whose draft is gone: they stay until copied or discarded.
    static func dictation(_ text: String, compose: ComposeCoordinator) -> PlainpostToastItem {
        PlainpostToastItem(
            id: "dictation", message: "Dictation saved",
            action: PlainpostToastAction("Copy", identifier: "mail.toast.dictation.copy") {
                DictationClipboard.copy(text)
                compose.forgetDictation()
            },
            dismissal: PlainpostToastAction(
                "Discard what you said", identifier: "mail.toast.dictation.dismiss", help: "Discard what you said"
            ) { compose.forgetDictation() },
            identifier: "mail.toast.dictation",
            announcement: "Dictation saved. Copy available.",
            lifetime: .sticky,
            onEnd: { [weak compose] ending in if ending == .dismissed { compose?.forgetDictation() } }
        )
    }

    /// The newest calendar create with something to say: "Event created · Open", or what still needs the user (it
    /// stays, with a ✕).
    static func calendar(
        _ toast: CalendarCreateToast, model: CalendarEventCreateModel, coordinator: CalendarCreateCoordinator
    ) -> PlainpostToastItem {
        let message = toast.detail.map { detail in
            let joiner = toast.title.last.map { ".!?…".contains($0) } == true ? " " : ". "
            return toast.title + joiner + detail
        } ?? toast.title
        return PlainpostToastItem(
            id: "calendar:\(ObjectIdentifier(model).hashValue):\(toast.hashValue)", message: message,
            action: toast.action.flatMap { action in
                toast.actionTitle.map { PlainpostToastAction($0, identifier: "calendar.toast.action") {
                    coordinator.perform(action, on: model)
                } }
            },
            dismissal: toast.isSticky ? PlainpostToastAction("Dismiss", identifier: "calendar.toast.dismiss") {
                model.dismissToast()
            } : nil,
            identifier: "calendar.toast",
            announcement: toast.announcement,
            lineLimit: 3,
            lifetime: toast.autoDismisses ? .standard : .sticky,
            onEnd: { [weak model] ending in
                // A sticky one comes back after a newer toast; one that has had its time goes.
                guard ending != .replaced || toast.autoDismisses, let model, model.toast == toast else { return }
                model.dismissToast()
            }
        )
    }

    /// A passing line with nothing to undo (the Mac's "No label named …").
    static func status(_ message: String, identifier: String) -> PlainpostToastItem {
        PlainpostToastItem(id: "status:\(UUID().uuidString)", message: message, identifier: identifier, lineLimit: 3)
    }
}

/// Feeds a window's toast slot from the session's features, on both apps. Each feature keeps its own state (its
/// `toast` or `notice`); this follows those and hands the slot the newest, so only one ever shows. A feature that
/// withdraws its toast (its window ended, ⌘Z undid it) takes it out of the slot.
@MainActor
final class MailToastFeed {
    let presenter: PlainpostToastPresenter
    /// The item each source last offered, by source.
    private var offered: [String: String] = [:]
    private var subscriptions: [String: AnyCancellable] = [:]

    init(presenter: PlainpostToastPresenter) {
        self.presenter = presenter
    }

    /// Follows `publisher` as `source`: each value is that source's toast now (nil: none). Replaces an earlier follow
    /// of the same source.
    func follow<P: Publisher>(_ source: String, _ publisher: P, item: @escaping @MainActor (P.Output) -> PlainpostToastItem?)
    where P.Failure == Never {
        subscriptions[source] = publisher.sink { [weak self] value in
            MainActor.assumeIsolated { self?.offer(source, item(value)) }
        }
    }

    /// Stops following `source`, and takes its toast out of the slot.
    func unfollow(_ source: String) {
        subscriptions[source] = nil
        offer(source, nil)
    }

    /// `source`'s toast is `item` now. The same toast updates in place (and never comes back once gone); a new one
    /// takes the slot.
    func offer(_ source: String, _ item: PlainpostToastItem?) {
        let previous = offered[source]
        guard let item else {
            if let previous {
                offered[source] = nil
                presenter.retract(previous)
            }
            return
        }
        if previous == item.id {
            presenter.update(item)
            return
        }
        offered[source] = item.id
        if let previous { presenter.retract(previous) }
        presenter.show(item)
    }

    /// Follows every toast the session's features show.
    func follow(session: MailSession) {
        let ledger = session.actions.ledger
        follow("ledger", ledger.$toast) { [weak ledger] toast in
            guard let toast, let ledger else { return nil }
            return MailToasts.ledger(toast, ledger: ledger)
        }
        let mute = session.mute
        follow("mute", mute.$toast) { [weak mute] toast in
            guard let toast, let mute else { return nil }
            return MailToasts.mute(toast, controller: mute)
        }
        let block = session.blockSender
        follow("block", block.$toast) { [weak block] toast in
            guard let toast, let block else { return nil }
            return MailToasts.block(toast, controller: block)
        }
        let unsubscribe = session.unsubscribe
        follow("unsubscribe", unsubscribe.$toast) { [weak unsubscribe] toast in
            guard let toast, let unsubscribe else { return nil }
            return MailToasts.unsubscribe(toast, controller: unsubscribe)
        }
        follow("scheduled", session.$scheduledMail.map { model in
            model.map { model in model.$notice.map { notice in notice.map { (notice: $0, model: model) } }.eraseToAnyPublisher() }
                ?? Just(nil).eraseToAnyPublisher()
        }.switchToLatest()) { pair in
            pair.map { MailToasts.scheduled($0.notice, model: $0.model) }
        }
        follow("snoozed", session.$snoozedMail.map { model in
            model.map { model in model.$notice.map { notice in notice.map { (notice: $0, model: model) } }.eraseToAnyPublisher() }
                ?? Just(nil).eraseToAnyPublisher()
        }.switchToLatest()) { pair in
            pair.map { MailToasts.snoozed($0.notice, model: $0.model) }
        }
        let needsSync = session.needsPlainpostSync
        follow("remindMe", needsSync.$toast) { [weak needsSync] toast in
            guard let toast, let needsSync else { return nil }
            return MailToasts.needsSync(toast, model: needsSync)
        }
        let undoSend = session.undoSend
        follow("undoSend", undoSend.$snackbarState.combineLatest(undoSend.$batchSummary)) { [weak session] state, batch in
            guard let state else { return nil }
            return MailToasts.undoSend(state, batch: batch) { request in session?.presentCompose(request) }
        }
        let compose = session.compose
        follow("dictation", compose.$savedDictation) { [weak compose] text in
            guard let text, let compose else { return nil }
            return MailToasts.dictation(text, compose: compose)
        }
    }

    /// Follows the calendar's creates (the window's coordinator; nil stops).
    func follow(calendar coordinator: CalendarCreateCoordinator?) {
        guard let coordinator else { return unfollow("calendar") }
        follow("calendar", coordinator.objectWillChange.receive(on: RunLoop.main).prepend(())) { [weak coordinator] _ in
            guard let coordinator, let current = coordinator.toast else { return nil }
            return MailToasts.calendar(current.toast, model: current.model, coordinator: coordinator)
        }
    }

    /// A passing line with nothing to undo.
    func say(_ message: String, identifier: String) {
        offer("status", MailToasts.status(message, identifier: identifier))
    }
}

/// Undo Send's words and identifiers, per state.
enum UndoSendToast {
    /// "Couldn’t send. Draft saved.", or the Sync Node's (or core's) reason when it gave one. "Draft saved." only
    /// while the draft is still in Drafts.
    static func failedMessage(reason: String?, draftSaved: Bool = true) -> String {
        let reason = reason ?? "Couldn’t send."
        return draftSaved ? "\(reason) Draft saved." : reason
    }

    static var queuedMessage: String { "Queued for \(NodeWording.current.productName)" }
    /// Undo reached the Sync Node after it had begun sending, and the message went.
    static let undoTooLateMessage = "Too late to undo. Sent."
    /// A Direct send the device's core hasn't handed to the server yet (it failed a try, or hasn't run it yet):
    /// it keeps trying (P6-j2).
    static let sendingLaterMessage = "Not sent yet. Plainpost will keep trying."
    /// A Direct send that went out after its window: the device couldn't run it on time (P6-j2).
    static let sentLateMessage = "Sent, later than planned."
    static var undoUnconfirmedMessage: String {
        "Couldn’t undo: \(NodeWording.current.yourName) didn’t answer. It may still send. Check Scheduled."
    }
    static let uncertainMessage = "Delivery uncertain. Check Sent mail before sending again."

    static func message(for state: UndoSendSnackbarState) -> String {
        switch state {
        case let .pending(_, deadline): UndoSendPendingPresentation(deadline: deadline, date: .now).message
        case .sending: "Sending…"
        case .sent: "Sent"
        case .queuedForSyncNode: queuedMessage
        case .uncertain: uncertainMessage
        case let .failed(_, reason, draftSaved): failedMessage(reason: reason, draftSaved: draftSaved)
        case .undoTooLate: undoTooLateMessage
        case .undoUnconfirmed: undoUnconfirmedMessage
        case .sendingLater: sendingLaterMessage
        case .sentLate: sentLateMessage
        }
    }

    /// Whether `state` shows a toast: not while a send goes out or has gone as expected.
    static func isShown(_ state: UndoSendSnackbarState) -> Bool {
        switch state {
        case .sending, .sent, .queuedForSyncNode: false
        case .pending, .uncertain, .failed, .undoTooLate, .undoUnconfirmed, .sendingLater, .sentLate: true
        }
    }

    /// Each state's toast is a toast of its own (read as it appears); a new send's countdown is a new one too.
    static func key(_ state: UndoSendSnackbarState) -> String {
        switch state {
        case let .pending(_, deadline): "pending:\(deadline.timeIntervalSinceReferenceDate)"
        case .sending: "sending"
        case .sent: "sent"
        case .queuedForSyncNode: "queued"
        case .uncertain: "uncertain"
        case let .failed(_, reason, draftSaved): "failed:\(reason ?? ""):\(draftSaved)"
        case .undoTooLate: "undoTooLate"
        case .undoUnconfirmed: "undoUnconfirmed"
        case .sendingLater: "sendingLater"
        case .sentLate: "sentLate"
        }
    }

    static func identifier(for state: UndoSendSnackbarState) -> String {
        switch state {
        case .pending: "composer.send-status.pending"
        case .sending: "composer.send-status.sending"
        case .sent: "composer.send-status.sent"
        case .queuedForSyncNode: "composer.send-status.queued"
        case .uncertain: "composer.send-status.uncertain"
        case .failed: "composer.send-status.failed"
        case .undoTooLate: "composer.send-status.undo-too-late"
        case .undoUnconfirmed: "composer.send-status.undo-unconfirmed"
        case .sendingLater: "composer.send-status.sending-later"
        case .sentLate: "composer.send-status.sent-late"
        }
    }

    /// The countdown's first tick: the moment the window opened, so each second lands on a whole number.
    static func timelineStart(deadline: Date) -> Date {
        deadline.addingTimeInterval(-TimeInterval(UndoSendCoordinator.undoWindowSeconds))
    }
}

#if DEBUG
extension MailSession {
    /// Every toast kind, for design captures on both apps (`PLAINPOST_UI_TEST_TOAST` on the iPhone, the Mac's
    /// `ToastMacSnapshotTests`).
    static let sampleToastNames = [
        "done", "trash", "mute", "mute-long", "block", "unsubscribe", "scheduled", "reminder", "remindMe",
        "undoSend", "sendFailed", "dictation", "calendar",
    ]

    /// Shows the toast `name` in this window's slot, held until dismissed: built by the feature's own item (its
    /// words, action and identifiers), over sample data.
    func showSampleToast(_ name: String) {
        let later = Date().addingTimeInterval(3_600)
        let ledger = actions.ledger
        func ledgerToast(_ title: String) -> PlainpostToastItem {
            MailToasts.ledger(UndoLedger.Toast(id: "sample:\(title)", model: MailUndoToastModel(title: title), madeAt: Date()), ledger: ledger)
        }
        var item: PlainpostToastItem? = switch name {
        case "done": ledgerToast("Done")
        case "trash": ledgerToast("Moved 12 to Trash")
        case "mute": MailToasts.mute(MuteToast(title: "Muted sbbclient@order.info.sbb.ch", expiresAt: later, ruleID: "sample"), controller: mute)
        case "mute-long":
            MailToasts.mute(MuteToast(
                title: "Muted notifications-noreply-billing@accounts.subscriptions.example.com", expiresAt: later, ruleID: "sample"
            ), controller: mute)
        case "block": MailToasts.block(BlockToast(value: "news@shop.example", expiresAt: later, ruleID: "sample"), controller: blockSender)
        case "unsubscribe": MailToasts.unsubscribe(UnsubscribeToast(title: "Unsubscribed from news@shop.example", openURL: nil), controller: unsubscribe)
        case "scheduled":
            MailToasts.notice(ScheduledMailNotice(title: "Scheduled for Mon 09:00", undo: .unsnooze([])), identifier: "scheduled.toast", undo: {}) {}
        case "reminder":
            MailToasts.notice(ScheduledMailNotice(title: "Reminder set for Tomorrow 08:00", undo: .unsnooze([])), identifier: "snooze.toast", undo: {}) {}
        case "remindMe": MailToasts.needsSync(NeedsPlainpostSyncModel.Toast(title: RemindMeRoute.checkFailedToast, offersRetry: true), model: needsPlainpostSync)
        case "undoSend":
            MailToasts.undoSend(.pending(snapshot: .preview(), deadline: Date().addingTimeInterval(30)), batch: nil) { _ in }
        case "sendFailed": MailToasts.undoSend(.failed(snapshot: .preview()), batch: nil) { _ in }
        case "dictation": MailToasts.dictation("Let's move the review to Friday.", compose: compose)
        case "calendar":
            PlainpostToastItem(
                id: "calendar:sample", message: "Event created without Google Meet.",
                action: PlainpostToastAction("Open", identifier: "calendar.toast.action") {}, identifier: "calendar.toast", lineLimit: 3
            )
        default: nil
        }
        guard item != nil else { return }
        item?.lifetime = .sticky
        toasts.show(item!)
    }
}
#endif
