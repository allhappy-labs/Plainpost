/// Reset Mail Storage found calendar writes still under way (the core's `calendar_busy`, phase 7 decision 6): the
/// reset waited its 15 s bound, changed nothing, and can be asked again with `force` ("Reset anyway"), which carries
/// the writes over as uncertain (their retry is safe) instead of waiting for them. Both apps' reset paths throw it: the
/// iPhone's in process, the Mac's from its service over XPC.
public struct MailStorageCalendarBusy: Error, Equatable, Sendable {
    /// The steps still in flight (0 when the Mac's service didn't say).
    public let steps: Int

    public init(steps: Int) {
        self.steps = steps
    }
}
