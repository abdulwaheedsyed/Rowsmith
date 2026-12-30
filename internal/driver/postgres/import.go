package postgres

import (
	"context"

	"rowsmith/internal/driver"
)

var _ driver.LinkedImporter = (*conn)(nil)

// BeginImport implements driver.BulkImporter.
func (c *conn) BeginImport(ctx context.Context, t *driver.Table, cols []string, empty bool) (driver.RowImporter, error) {
	p, err := c.pool(ctx, t.Ref.Database)
	if err != nil {
		return nil, err
	}
	return p.eng.BeginImport(ctx, t, cols, empty)
}

// BeginImportEmptying implements driver.LinkedImporter.
func (c *conn) BeginImportEmptying(ctx context.Context, t *driver.Table, cols []string, empty []driver.Emptying) (driver.RowImporter, error) {
	p, err := c.pool(ctx, t.Ref.Database)
	if err != nil {
		return nil, err
	}
	return p.eng.BeginImportEmptying(ctx, t, cols, empty)
}
