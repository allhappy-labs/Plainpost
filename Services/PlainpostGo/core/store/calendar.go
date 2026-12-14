package store

// CalendarFileName is the device calendar's database file, beside FileName in the same data directory (phase 7
// plan, decision 6): its own file and lifecycle, keyed by the mail file's epoch, so a reader never mixes one
// epoch's mail with another's calendar. core/store/calendarsqlite implements it.
const CalendarFileName = "core-calendar.sqlite"
