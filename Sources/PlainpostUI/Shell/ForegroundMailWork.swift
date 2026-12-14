/// What runs while the app is in the foreground (the iPhone's root lifecycle): the device's Sync Node mail (mirror and
/// pending changes) and the Direct accounts' sync. The Node mail runs whether or not the device has a mail account
/// yet: a phone that kept its Sync Node membership through a reinstall or a store reset has none until the Node
/// client's first pass brings them in, so stopping it there for want of accounts would never let them arrive (on a slow
/// link that first pass was cancelled at launch and the inbox stayed empty). The Mac runs its Node mirror in its
/// service, not behind the app's route: this is the iPhone's rule.
public enum ForegroundMailWork {
    /// The device's Sync Node mail runs: the app is active and may write.
    public static func runsNodeMail(isActive: Bool, readOnly: Bool, skipsSync: Bool = false) -> Bool {
        isActive && !readOnly && !skipsSync
    }

    /// The Direct accounts' sync runs too: the same, on a route with the device's mail accounts.
    public static func runsDirectSync(isActive: Bool, hasMailAccounts: Bool, readOnly: Bool, skipsSync: Bool = false) -> Bool {
        runsNodeMail(isActive: isActive, readOnly: readOnly, skipsSync: skipsSync) && hasMailAccounts
    }
}
