import SwiftUI

/// What the Mac sidebar lists from the models: Scheduled where a Node account offers it, and the
/// counts of Scheduled and of Reminders (which shows on every account), for their badges.
struct ScheduledMailSidebarState: Equatable {
    var destinations: [PlainpostDestination] = []
    var counts: [PlainpostDestination: Int] = [:]

    init(showsScheduled: Bool, scheduledCount: Int, dueFollowUpCount: Int) {
        if showsScheduled {
            destinations.append(.scheduled)
            counts[.scheduled] = scheduledCount
        }
        counts[.reminders] = dueFollowUpCount
    }

    /// The same, with the live reminders in the Reminders count.
    func adding(reminderCount: Int) -> ScheduledMailSidebarState {
        var state = self
        state.counts[.reminders, default: 0] += reminderCount
        return state
    }

    @MainActor
    init(model: ScheduledMailModel?) {
        guard let model else {
            self.init(showsScheduled: false, scheduledCount: 0, dueFollowUpCount: 0)
            return
        }
        self.init(showsScheduled: model.showsScheduled, scheduledCount: model.scheduled.count, dueFollowUpCount: model.followUps.count)
    }
}

/// Observes the model so the sidebar's rows and badges follow it. Loads the lists once, so the
/// badges are right before Scheduled or Reminders is opened.
struct ScheduledMailSidebarHost<Content: View>: View {
    @ObservedObject var model: ScheduledMailModel
    @ViewBuilder let content: (ScheduledMailSidebarState) -> Content

    var body: some View {
        content(ScheduledMailSidebarState(model: model))
            .task { await model.reload() }
    }
}

/// Observes the snooze model so the Reminders badge follows it, on top of the scheduled
/// mailboxes' state. Loads once, so the badge is right before Reminders is opened.
struct SnoozedMailSidebarHost<Content: View>: View {
    @ObservedObject var model: SnoozedMailModel
    let base: ScheduledMailSidebarState
    @ViewBuilder let content: (ScheduledMailSidebarState) -> Content

    var body: some View {
        content(base.adding(reminderCount: model.rows.count))
            .task { await model.reload() }
    }
}
