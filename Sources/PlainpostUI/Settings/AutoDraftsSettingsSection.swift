import Combine
import Foundation
import PlainpostCore
import SwiftUI

/// Settings › AI › Auto Drafts: the toggle, the daily limit and today's count, on this device.
@MainActor
public final class AutoDraftSettingsModel: ObservableObject {
    @Published public private(set) var isEnabled: Bool
    @Published public private(set) var dailyCap: Int

    private let defaults: UserDefaults
    private let usedToday: () -> Int
    private let didChange: () -> Void

    public init(defaults: UserDefaults = .standard, usedToday: @escaping () -> Int, didChange: @escaping () -> Void) {
        self.defaults = defaults
        self.usedToday = usedToday
        self.didChange = didChange
        let settings = AutoDraftSettings.load(from: defaults)
        isEnabled = settings.isEnabled
        dailyCap = settings.dailyCap
    }

    public func setEnabled(_ enabled: Bool) {
        guard enabled != isEnabled else { return }
        defaults.set(enabled, forKey: AutoDraftSettings.enabledKey)
        isEnabled = enabled
        didChange()
    }

    public func setDailyCap(_ cap: Int) {
        let clamped = min(max(cap, AutoDraftBudget.range.lowerBound), AutoDraftBudget.range.upperBound)
        defaults.set(clamped, forKey: AutoDraftSettings.dailyCapKey)
        dailyCap = clamped
    }

    public var usageLine: String { "\(usedToday()) of \(dailyCap) used today" }
}

/// What the Settings section and the onboarding step say.
enum AutoDraftsCopy {
    static let title = "Auto Drafts"
    /// The Settings switch, under the section's title.
    static let toggleTitle = "Write reply drafts"
    static let detail = "Writes reply drafts for Important mail that needs an answer. Nothing is sent without you."
    static let dailyLimit = "Daily limit"
    static let turnOnAI = "Turn on AI to use Auto Drafts"

    /// The Settings section's footer: why it's off, or who reads the mail and, for a paid
    /// provider, today's count ("… at most 30 a day. 3 of 30 used today.").
    static func settingsFooter(isAIOff: Bool, privacyLine: String, usageLine: String?) -> String {
        if isAIOff { return turnOnAI + "." }
        guard let usageLine else { return privacyLine }
        return "\(privacyLine) \(usageLine.prefix(1).uppercased())\(usageLine.dropFirst())."
    }

    /// Names who reads the mail and, for a paid provider, the most it does in a day.
    /// Only the Mac and the iPhone write Auto Drafts, so `ThisDevice.name` is the right word here.
    static func privacyLine(providerID: String, modelID: String, cap: Int, device: String = ThisDevice.name) -> String {
        guard let vendor = AIProviderSelection.remoteVendor(providerID) else {
            return "Drafts are written on this \(device). Your mail doesn't leave it."
        }
        let model = modelID.trimmingCharacters(in: .whitespacesAndNewlines)
        let provider = model.isEmpty ? vendor.displayName : "\(vendor.displayName) (\(model))"
        return "Each conversation that gets a draft is sent to \(provider), at most \(cap) a day."
    }
}

struct AutoDraftsSettingsSection: View {
    @ObservedObject var model: AutoDraftSettingsModel
    let providerID: String
    let modelName: String

    private var isAIOff: Bool { providerID == AIProviderSelection.offProviderID }
    private var isPaid: Bool { AIProviderSelection.isPaid(providerID) }
    /// Names the model the user typed for their own key, as the privacy note must.
    private var privacyLine: String {
        AutoDraftsCopy.privacyLine(providerID: providerID, modelID: modelName, cap: model.dailyCap)
    }

    private var footer: String {
        AutoDraftsCopy.settingsFooter(isAIOff: isAIOff, privacyLine: privacyLine, usageLine: isPaid ? model.usageLine : nil)
    }

    var body: some View {
        FormSection(AutoDraftsCopy.title) {
            FormToggle(
                AutoDraftsCopy.toggleTitle, subtitle: AutoDraftsCopy.detail,
                isOn: Binding(get: { model.isEnabled && !isAIOff }, set: { model.setEnabled($0) }),
                identifier: "settings.ai.autoDrafts"
            )
            .disabled(isAIOff)
            if isPaid, !isAIOff {
                FormStepper(
                    AutoDraftsCopy.dailyLimit,
                    value: Binding(get: { model.dailyCap }, set: { model.setDailyCap($0) }),
                    in: AutoDraftBudget.range, identifier: "settings.ai.autoDrafts.cap"
                )
            }
        } footer: {
            Text(footer)
                .accessibilityIdentifier(isAIOff ? "settings.ai.autoDrafts.off" : "settings.ai.autoDrafts.privacy")
        }
    }
}
