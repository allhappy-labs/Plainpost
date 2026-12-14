import SwiftUI

/// The translation languages as the system lists languages: the chosen and preferred ones under
/// Suggested, then every language A to Z, a checkmark on the chosen one. Picking one calls
/// `onPick` (the iPhone goes back; the Mac closes its popover). One list for both apps.
struct TranslationLanguageList: View {
    @ObservedObject var viewModel: TranslationLanguageSettingsViewModel
    let onPick: () -> Void

    var body: some View {
        List {
            let suggested = viewModel.suggestedOptions
            if !suggested.isEmpty {
                Section("Suggested") {
                    ForEach(suggested) { row($0) }
                }
            }
            Section(suggested.isEmpty ? "" : "All languages") {
                ForEach(viewModel.otherOptions) { row($0) }
            }
        }
        .overlay {
            if viewModel.filteredOptions.isEmpty {
                ContentUnavailableView.search(text: viewModel.query)
            }
        }
        .accessibilityIdentifier("settings.translation.list")
    }

    private func row(_ option: TranslationLanguageOption) -> some View {
        let isChosen = option.id == viewModel.selectedLanguageID
        // form-kit-lint: allow (a row of the system-style language list, not a form action)
        return Button {
            viewModel.selectLanguage(option.id)
            onPick()
        } label: {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(option.localizedName)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    // A language named in the reader's own language and in English when they differ.
                    if option.englishName != option.localizedName {
                        Text(option.englishName)
                            .font(PlainpostTokens.Typography.caption)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                }
                Spacer(minLength: 0)
                if isChosen {
                    Image(systemName: "checkmark")
                        .font(PlainpostTokens.Typography.body.weight(.semibold))
                        .foregroundStyle(PlainpostTokens.Palette.accent)
                        .accessibilityHidden(true)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(isChosen ? .isSelected : [])
        .accessibilityIdentifier("settings.translation.language.\(option.id)")
    }
}

#if os(iOS)
/// iPhone: Settings › AI › Translate messages to, a pushed page with the system's search bar.
struct TranslationLanguagePage: View {
    @ObservedObject var viewModel: TranslationLanguageSettingsViewModel
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        TranslationLanguageList(viewModel: viewModel) { dismiss() }
            .listStyle(.insetGrouped)
            .searchable(text: $viewModel.query, placement: .navigationBarDrawer(displayMode: .always), prompt: "Search languages")
            .autocorrectionDisabled()
            .navigationTitle("Translation Language")
            .navigationBarTitleDisplayMode(.inline)
            .onAppear { viewModel.query = "" }
    }
}
#endif

/// Mac: the language list in the row's popover, under a search field that has the focus.
struct TranslationLanguagePickerPopover: View {
    @ObservedObject var viewModel: TranslationLanguageSettingsViewModel
    @Binding var isPresented: Bool
    @FocusState private var isSearchFieldFocused: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            SearchField(
                "Search languages", text: $viewModel.query, style: .inline, isFocused: $isSearchFieldFocused,
                accessibilityIdentifier: "settings.translation.search"
            )
            .padding([.horizontal, .top], PlainpostTokens.Spacing.m)
            TranslationLanguageList(viewModel: viewModel) { isPresented = false }
                #if os(macOS)
                .listStyle(.plain)
                .scrollContentBackground(.hidden)
                #endif
        }
        .frame(width: 300, height: 380)
        .onAppear { isSearchFieldFocused = true }
    }
}
