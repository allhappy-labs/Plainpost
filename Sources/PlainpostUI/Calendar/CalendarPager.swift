import Observation
import SwiftUI

/// Pages the calendar sideways, on the iPhone: a swipe brings the day, three days, week or month before or after into
/// view, and once it settles the model moves there (`CalendarWeekViewModel.swipe`). The pages beside the one on screen
/// draw from the windows read ahead (`CalendarWeekViewModel.neighbours`). The Mac shows the one page: it moves with
/// ‹ ›, J and K. VoiceOver moves with a three-finger swipe (the scroll action) as well.
struct CalendarPager<Page: View>: View {
    @ObservedObject var model: CalendarWeekViewModel
    /// A page, for the date it shows (`CalendarWeekViewModel.pageDate`); `isCurrent` for the one on screen.
    @ViewBuilder let page: (_ date: Date, _ isCurrent: Bool) -> Page
    #if os(iOS)
    /// The page the scroll view rests on, by its offset from the date on screen.
    @State private var position: Int? = 0
    /// The hours' vertical offset, shared by the pages so a swipe keeps the hour in view.
    @State private var hours = CalendarHoursScroll()
    #endif

    var body: some View {
        #if os(iOS)
        if let step = model.mode.step {
            ScrollView(.horizontal) {
                LazyHStack(spacing: 0) {
                    ForEach(-1...1, id: \.self) { offset in
                        Group {
                            if let date = model.pageDate(offset) { page(date, offset == 0) }
                        }
                        .containerRelativeFrame(.horizontal)
                        .id(offset)
                    }
                }
                .scrollTargetLayout()
            }
            .scrollTargetBehavior(.paging)
            // It opens on the middle page, the date on screen: the binding alone doesn't place a new scroll view.
            .defaultScrollAnchor(.center, for: .initialOffset)
            .scrollPosition(id: $position)
            .scrollIndicators(.hidden)
            .scrollBounceBehavior(.always, axes: .horizontal)
            .environment(hours)
            .onScrollPhaseChange { _, phase in
                // A swipe starting: the pages beside the one on screen take its hours, so the page coming in shows them.
                if phase == .tracking || phase == .interacting { hours.syncs += 1 }
            }
            .onChange(of: position) { _, offset in
                guard let offset, offset != 0 else { return }
                // The page swiped to becomes the one on screen: the pages shift under it, back to the middle.
                var moved = Transaction()
                moved.disablesAnimations = true
                withTransaction(moved) {
                    position = 0
                    model.swipe(step, by: offset)
                }
            }
            .accessibilityScrollAction { edge in
                switch edge {
                case .leading: model.swipe(step, by: -1)
                case .trailing: model.swipe(step, by: 1)
                default: break
                }
            }
            .accessibilityIdentifier("calendar.pager")
        } else {
            page(model.selectedDate, true)
        }
        #else
        page(model.selectedDate, true)
        #endif
    }
}

/// The hour grid's vertical offset across the pager's pages: the page on screen writes it as it scrolls, and the pages
/// beside it scroll to it when a swipe starts (`syncs`), or open at it rather than on their own opening hour.
@MainActor @Observable
final class CalendarHoursScroll {
    /// Nil until the page on screen has scrolled. Not observed: it changes with every frame of a scroll.
    @ObservationIgnored var y: CGFloat?
    /// Bumped as a swipe starts.
    var syncs = 0
}
