package calendarsqlite

import (
	"context"
	"database/sql"
	"fmt"
)

// ExecRaw runs statements on the calendar file at path, outside any store: for other packages' tests that set up what
// an older build or a dropped cache left behind. Only this package and core/store/sqlite may use SQL in the core
// (internal/boundary), so a test elsewhere comes here rather than open the file itself.
func ExecRaw(ctx context.Context, path string, statements ...string) error {
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return nil
}
