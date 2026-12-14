import Observation
import SwiftUI

/// Where a kit form is shown: a Settings page (the Mac's 640 pt column on the settings canvas)
/// or a sheet (the column fills the sheet, with the sheet's margins).
public enum PlainpostFormLayout: Equatable, Sendable, CaseIterable {
    case page, sheet
}

/// The kit's form, one per platform: the Mac's Plainpost grouped form (`SettingsFormStyle`:
/// cards on the settings canvas, 38 pt rows, inset hairlines), the iPhone's inset-grouped
/// `Form`. Its content is `FormSection`s of form rows (`FormTextField`, `FormPicker`,
/// `FormToggle`, `FormStepper`, `FormActionRow`, `FormLink`, `FormStatus`, `FormRow`).
struct PlainpostForm<Content: View>: View {
    let layout: PlainpostFormLayout
    @ViewBuilder var content: Content

    init(layout: PlainpostFormLayout = .page, @ViewBuilder content: () -> Content) {
        self.layout = layout
        self.content = content()
    }

    var body: some View {
        #if os(macOS)
        Form { content }
            .formStyle(SettingsFormStyle(layout: layout))
        #else
        Form { content }
            .formStyle(.grouped)
            // One gap between groups whether or not the one above has a footer: the system's
            // default left a footer's words close under the next header (`FormMetrics.phoneSectionSpacing`).
            .listSectionSpacing(.custom(FormMetrics.phoneSectionSpacing))
        #endif
    }
}

/// One group of a kit form: a sentence-case title over the rows (Mac: the 11 pt semibold
/// settings group title; iPhone: the system's), the rows in one card, and the notes that
/// explain them in the footer under the card, never as grey rows inside it. On the iPhone
/// its text fields share one value column (`FormLabelColumn`).
struct FormSection<Content: View, Footer: View>: View {
    let title: String?
    @ViewBuilder var content: Content
    @ViewBuilder var footer: Footer
    @State private var column = FormLabelColumn()

    init(_ title: String? = nil, @ViewBuilder content: () -> Content, @ViewBuilder footer: () -> Footer) {
        self.title = title
        self.content = content()
        self.footer = footer()
    }

    var body: some View {
        Section {
            content.environment(\.formLabelColumn, column)
        } header: {
            if let title {
                Text(title).modifier(FormSectionTitle())
            }
        } footer: {
            footer
        }
    }
}

extension FormSection where Footer == FormFooterText {
    /// A section whose footer is a sentence or two (or none).
    init(_ title: String? = nil, footer: String? = nil, @ViewBuilder content: () -> Content) {
        self.init(title, content: content, footer: { FormFooterText(footer) })
    }
}

/// A section footer's words; nothing at all when there are none.
struct FormFooterText: View {
    let text: String?

    init(_ text: String?) {
        self.text = text
    }

    var body: some View {
        if let text, !text.isEmpty {
            Text(text)
        }
    }
}

/// The iPhone value column of one `FormSection`: each field's label reports its width, and
/// every label takes the widest (clamped by `FormMetrics.phoneLabelColumn`), so the values of a
/// section start at one x, as Contacts' edit form. The Mac's fields line up on their own (one
/// box width, trailing).
@MainActor @Observable
final class FormLabelColumn {
    private var widths: [UUID: CGFloat] = [:]

    var width: CGFloat? { widths.isEmpty ? nil : FormMetrics.phoneLabelColumn(Array(widths.values)) }

    func report(_ id: UUID, width: CGFloat) {
        guard widths[id] != width else { return }
        widths[id] = width
    }

    func remove(_ id: UUID) {
        widths[id] = nil
    }
}

extension EnvironmentValues {
    /// The enclosing `FormSection`'s value column (iPhone); nil outside one.
    @Entry var formLabelColumn: FormLabelColumn? = nil
}

/// A section's title. Mac: the settings group title (11 pt semibold, secondary); in the Plainpost
/// settings form, which spaces its groups itself, the type alone; in a native grouped form, its
/// padding adjusted to the same spacing (`SettingsGroupSpacing`). iPhone: the system's header.
private struct FormSectionTitle: ViewModifier {
    #if os(macOS)
    @Environment(\.settingsRowLayout) private var settingsRowLayout
    #endif

    func body(content: Content) -> some View {
        #if os(macOS)
        content
            .font(PlainpostTokens.Typography.sectionHeader)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .padding(.top, settingsRowLayout ? 0 : SettingsGroupSpacing.headerTopAdjustment)
            .padding(.bottom, settingsRowLayout ? 0 : SettingsGroupSpacing.headerBottomAdjustment)
        #else
        content
        #endif
    }
}
