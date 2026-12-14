/// Who the core requests a task makes are for (team-foundations design 2.7, TF-14, #24): the actor every
/// `RequestEnvelope.attributed` envelope carries, so a mutation is journaled, signed and logged as it. Set it around
/// work done for someone other than the channel's person, as `ModelCallContext.current` is set for model calls: Ask
/// Mail's turn (`askMail(runID:)`), a rule's or the Smart Inbox's writes (`rule`). Unset, a request names no actor and
/// the core takes its channel's (`Config.channelActor`: the app's person; the Mac service stamps each client's own).
public enum CoreRequestActor {
    @TaskLocal public static var current: CoreAPIV1.ActionActor?

    /// A rule's change (the rule engine, Auto Done, the Smart Inbox).
    public static let rule = CoreAPIV1.ActionActor(origin: .rule, surface: .rule)

    /// Ask Mail acting in its turn's run.
    public static func askMail(runID: String) -> CoreAPIV1.ActionActor {
        CoreAPIV1.ActionActor(origin: .agent, runID: runID, surface: .agentChat)
    }
}

extension CoreAPIV1.RequestEnvelope {
    /// `request`'s envelope, naming the task's actor (`CoreRequestActor.current`; nil: the channel's).
    public static func attributed(_ request: CoreAPIV1.Request, traceID: String? = nil) -> CoreAPIV1.RequestEnvelope {
        CoreAPIV1.RequestEnvelope(request: request, traceID: traceID, actor: CoreRequestActor.current)
    }
}
