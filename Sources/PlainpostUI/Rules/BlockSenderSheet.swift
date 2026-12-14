import PlainpostCore
import SwiftUI

/// "Block sender@x.com?": one view for the iPhone sheet and the Mac sheet window.
struct BlockSenderSheet: View {
    @ObservedObject var controller: BlockSenderController
    let model: BlockSenderSheetModel
    #if os(iOS)
    /// The sheet is as tall as its content, so no empty band sits above or below it.
    @State private var contentHeight: CGFloat = 320
    #endif

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text(model.title)
                .font(PlainpostTokens.Typography.sheetTitle)
                .accessibilityIdentifier("block.title")
            Text(model.footnote)
                .foregroundStyle(.secondary)
            if model.showsExistingToggle {
                Toggle(model.existingToggleTitle, isOn: Binding(
                    get: { controller.sheet?.moveExisting ?? false },
                    set: { controller.setMoveExisting($0) }
                ))
                .accessibilityIdentifier("block.moveExisting")
                if let note = model.existingNote {
                    Text(note)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .accessibilityIdentifier("block.existingNote")
                }
            }
            buttons
        }
        .padding(24)
        #if os(iOS)
        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { contentHeight = $0 }
        .presentationDetents([.height(contentHeight)])
        #else
        .frame(minWidth: 420)
        #endif
    }

    @ViewBuilder private var buttons: some View {
        #if os(iOS)
        // Two large pills, one under the other, each the full width: Block, then Cancel. The kit's
        // large size, so each is a full tap target (`PlainpostButtonMetrics.height(.large)`).
        VStack(spacing: 12) {
            Button("Block", role: .destructive) { controller.confirm() }
                .buttonStyle(.plainpost(.destructive, size: .large, shape: .capsule, fillsWidth: true))
                .accessibilityIdentifier("block.confirm")
            Button("Cancel", role: .cancel) { controller.cancel() }
                .buttonStyle(.plainpost(.secondary, size: .large, shape: .capsule, fillsWidth: true))
                .accessibilityIdentifier("block.cancel")
        }
        .padding(.top, 8)
        #else
        HStack {
            Spacer()
            Button("Cancel", role: .cancel) { controller.cancel() }
                .keyboardShortcut(.cancelAction)
                .accessibilityIdentifier("block.cancel")
            // No Return default: blocking is destructive, so it takes a deliberate click.
            Button("Block", role: .destructive) { controller.confirm() }
                .buttonStyle(.plainpost(.destructive))
                .accessibilityIdentifier("block.confirm")
        }
        #endif
    }
}
