#if DEBUG
import SwiftUI

/// The design kit's Forms page: every form kit component (`Sources/PlainpostUI/Design/Form`)
/// in every state, in the kit's own form, as each app draws it. Focus, which a screenshot
/// can't reach, is drawn from `FormFieldLook` as static boxes. Opened from the gallery's page
/// switch, or straight away with `PLAINPOST_DESIGN_KIT_PAGE=forms`.
struct DesignKitGalleryForms: View {
    private enum Plan: String, CaseIterable, Identifiable {
        case free, plus, team
        var id: String { rawValue }
        var title: String { rawValue.capitalized }
    }

    @State private var name = "Sam Rivera"
    @State private var empty = ""
    @State private var key = "sk-ant-api03-secret"
    @State private var model = "claude-haiku-5-5"
    @State private var wrong = "imap.example"
    @State private var about = "A small design studio in Lisbon. We make brand identities and websites."
    @State private var prose = ""
    @State private var plan = Plan.plus
    @State private var density = Plan.free
    @State private var inline = Plan.team
    @State private var on = true
    @State private var off = false
    @State private var limit = 30
    @State private var choosing = false

    private let suggestions = [
        FormSuggestion(id: "claude-haiku-5-5", title: "Claude Haiku 5.5", note: "Fastest, lowest cost"),
        FormSuggestion(id: "claude-sonnet-5-5", title: "Claude Sonnet 5.5", note: "Balanced"),
    ]

    var body: some View {
        PlainpostForm {
            FormSection("Rows", footer: "A section's notes go here, in its footer, never as grey rows in the card.") {
                FormRow("A row", subtitle: "Its subtitle, in caption secondary, wraps rather than truncates.")
                FormRow("With an icon", icon: "sparkles")
                FormValueRow("A value", value: "Ready")
                FormLink("A page", value: "42 requests") { Text("Pushed page") }
                FormLink("An action", action: {})
                FormLink("A custom label", action: {}) {
                    FormRow("Olha’s iPhone", subtitle: "Not seen for 23 days", icon: "iphone")
                }
                FormLink("A web page", url: URL(string: "https://example.com")!)
            }
            FormSection("Text fields") {
                FormTextField("Empty", text: $empty, prompt: "Prompt")
                FormTextField("Filled", subtitle: "With a subtitle", text: $name, kind: .name)
                FormTextField("API key", text: $key, kind: .password)
                FormTextField("Model", text: $model, kind: .host, suggestions: suggestions)
                FormTextField("Ask Mail model", text: $empty, prompt: "claude-sonnet-5-5", kind: .host, suggestions: suggestions)
                FormTextField("Invalid", text: $wrong, kind: .host, isInvalid: true)
                FormTextField("Disabled", text: $name).disabled(true)
                FormTextField("About your company", text: $about, prompt: "What it does", lines: 2...4)
                FormTextEditor("Long text", text: $prose, prompt: "Describe how you write", height: 100)
            }
            #if os(macOS)
            FormSection("Field box · state", footer: "Focus can't be captured; the boxes show FormFieldLook's states.") {
                FormRow("Rest · focused · invalid · disabled") {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        box(.look(chrome: .box))
                        box(.look(chrome: .box, isFocused: true))
                        box(.look(chrome: .box, isInvalid: true))
                        box(.look(chrome: .box, isEnabled: false))
                    }
                }
            }
            #endif
            FormSection("Choices") {
                FormPicker("Menu", selection: $plan, optionTitle: \.title)
                FormPicker("Segmented", selection: $density, style: .segmented, optionTitle: \.title)
                FormPicker("Disabled", selection: $plan, optionTitle: \.title).disabled(true)
                FormChooser("Chooser", value: "English", isPresented: $choosing) { Text("A chooser").padding() }
            }
            FormSection("Inline picker", footer: "Each option a row; the checkmark marks the chosen one.") {
                FormPicker("Plan", selection: $inline, options: Plan.allCases.map {
                    FormPickerOption($0, $0.title, subtitle: $0 == .team ? "With a subtitle" : nil)
                }, style: .inline)
            }
            FormSection("Switches and steppers") {
                FormToggle("On", isOn: $on)
                FormToggle("Off", subtitle: "With a subtitle under the title.", isOn: $off)
                FormToggle("Disabled", isOn: $on).disabled(true)
                FormStepper("Daily limit", value: $limit, in: 1...200)
            }
            FormSection("Buttons", footer: "Mac: glass buttons trailing, the primary last. iPhone: each a text row, the primary first.") {
                FormActionRow("A described action", subtitle: "Its subtitle explains it.") {
                    FormButton("Do It…") {}
                }
                FormActionRow {
                    FormButton("Check Connection") {}
                } primary: {
                    FormButton("Save", role: .primary) {}
                }
                FormActionRow {
                    FormStatus(.ok, "Connected. claude-haiku-5-5 answered.")
                } secondary: {
                    FormButton("Check Connection", isWorking: true) {}
                } primary: {
                    FormButton("Save", role: .primary) {}
                }
                FormActionRow {
                    FormButton("Clear", role: .destructive) {}
                } primary: {
                    FormButton("Learn Again") {}
                }
                FormActionRow {
                    FormButton("Disabled", role: .primary) {}.disabled(true)
                }
                FormActionRow {
                    FormButton("A link", role: .link) {}
                }
            }
            FormSection("Status") {
                FormStatus(.ok, "Connected.")
                FormStatus(.attention, "Add your API key to use Anthropic.")
                FormStatus(.error, "Couldn't reach Anthropic.")
                FormStatus(.working, "Checking…")
                FormStatus(.note, "Recorded on this device only.")
            }
            FormSection("Standalone action") {
            } footer: {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                    Text("Outside a list: a page's or a sheet's one main action.")
                    FormPrimaryAction("Continue") {}
                    FormPrimaryAction("Saving…", isWorking: true) {}
                }
            }
        }
        .accessibilityIdentifier("designKit.forms")
    }

    #if os(macOS)
    private func box(_ look: FormFieldLook) -> some View {
        let shape = RoundedRectangle(cornerRadius: FormMetrics.fieldRadius, style: .continuous)
        return shape.fill(look.fill ?? .clear)
            .overlay(shape.strokeBorder(look.stroke ?? .clear, lineWidth: look.strokeWidth))
            .frame(width: 56, height: FormMetrics.macFieldHeight)
    }
    #endif
}
#endif
