import Foundation

extension ComposerViewModel {
    /// Move to Bcc, from the several-people banner: the first To recipient stays in To (the
    /// first Cc when To is empty, so the message still has someone to address), and everyone
    /// else in To and Cc moves to Bcc after whoever is there already. Order is kept, and an
    /// address already in Bcc isn't added twice.
    ///
    /// It goes through the same `to`, `cc` and `bcc` setters typing does, so autosave and
    /// unsaved-changes tracking see it as an edit.
    func moveRecipientsToBcc() {
        let toTokens = RecipientTokenModel.prefilled(to).tokens
        let ccTokens = RecipientTokenModel.prefilled(cc).tokens
        let moving = toTokens + ccTokens
        guard let kept = moving.first, moving.count > 1 else { return }
        var newTo = RecipientTokenModel(text: "")
        newTo.commit(kept.address, name: kept.name)
        var newBcc = RecipientTokenModel.prefilled(bcc)
        for token in moving.dropFirst() where token.id != kept.id {
            newBcc.commit(token.address, name: token.name)
        }
        to = newTo.text
        cc = ""
        bcc = newBcc.text
    }
}
