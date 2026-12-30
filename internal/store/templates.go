package store

import "context"

// MigrationTemplate is a saved migration setup.
type MigrationTemplate struct {
	ID          string
	OwnerID     string
	OwnerName   string
	Name        string
	Description string
	Visibility  string // private or team
	Source      TemplateSide
	Target      TemplateSide
	Tables      int    // how many it copies
	NewTables   bool   // also copy tables added to the source later
	Choices     string // migrate.Choices (JSON)
	CreatedAt   int64
	UpdatedAt   int64
}

// TemplateSide is one end of a template. ConnectionID is empty once the
// connection is deleted; Name is what it was called when saved.
type TemplateSide struct {
	ConnectionID string
	Name         string
	Engine       string
	Database     string
	Schema       string
}

const templateSelect = `SELECT t.id, t.owner_id, u.name, t.name, t.description, t.visibility,
	COALESCE(t.source_id, ''), t.source_name, t.source_engine, t.source_database, t.source_schema,
	COALESCE(t.target_id, ''), t.target_name, t.target_engine, t.target_database, t.target_schema,
	t.tables, t.new_tables, t.choices, t.created_at, t.updated_at
	FROM migration_templates t JOIN users u ON u.id = t.owner_id`

func scanTemplate(row interface{ Scan(...any) error }) (*MigrationTemplate, error) {
	var x MigrationTemplate
	if err := row.Scan(&x.ID, &x.OwnerID, &x.OwnerName, &x.Name, &x.Description, &x.Visibility,
		&x.Source.ConnectionID, &x.Source.Name, &x.Source.Engine, &x.Source.Database, &x.Source.Schema,
		&x.Target.ConnectionID, &x.Target.Name, &x.Target.Engine, &x.Target.Database, &x.Target.Schema,
		&x.Tables, &x.NewTables, &x.Choices, &x.CreatedAt, &x.UpdatedAt); err != nil {
		return nil, notFound(err)
	}
	return &x, nil
}

// SaveTemplate creates a template, or updates one read from the store.
func (s *Store) SaveTemplate(ctx context.Context, x *MigrationTemplate) error {
	x.UpdatedAt = now()
	if x.CreatedAt == 0 {
		x.CreatedAt = x.UpdatedAt
		_, err := s.db.ExecContext(ctx, `INSERT INTO migration_templates (id, owner_id, name, description, visibility,
			source_id, source_name, source_engine, source_database, source_schema,
			target_id, target_name, target_engine, target_database, target_schema, tables, new_tables, choices, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, x.ID, x.OwnerID, x.Name, x.Description, x.Visibility,
			nullable(x.Source.ConnectionID), x.Source.Name, x.Source.Engine, x.Source.Database, x.Source.Schema,
			nullable(x.Target.ConnectionID), x.Target.Name, x.Target.Engine, x.Target.Database, x.Target.Schema,
			x.Tables, b2i(x.NewTables), x.Choices, x.CreatedAt, x.UpdatedAt)
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE migration_templates SET name = ?, description = ?, visibility = ?,
		source_id = ?, source_name = ?, source_engine = ?, source_database = ?, source_schema = ?,
		target_id = ?, target_name = ?, target_engine = ?, target_database = ?, target_schema = ?,
		tables = ?, new_tables = ?, choices = ?, updated_at = ? WHERE id = ?`, x.Name, x.Description, x.Visibility,
		nullable(x.Source.ConnectionID), x.Source.Name, x.Source.Engine, x.Source.Database, x.Source.Schema,
		nullable(x.Target.ConnectionID), x.Target.Name, x.Target.Engine, x.Target.Database, x.Target.Schema,
		x.Tables, b2i(x.NewTables), x.Choices, x.UpdatedAt, x.ID)
	return affected(res, err)
}

func (s *Store) TemplateByID(ctx context.Context, id string) (*MigrationTemplate, error) {
	return scanTemplate(s.db.QueryRowContext(ctx, templateSelect+` WHERE t.id = ?`, id))
}

// TemplatesFor lists a person's own templates and the team's, by name.
func (s *Store) TemplatesFor(ctx context.Context, userID string) ([]*MigrationTemplate, error) {
	rows, err := s.db.QueryContext(ctx, templateSelect+` WHERE t.owner_id = ? OR t.visibility = 'team' ORDER BY t.name COLLATE NOCASE, t.created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*MigrationTemplate{}
	for rows.Next() {
		x, err := scanTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) DeleteTemplate(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM migration_templates WHERE id = ?`, id)
	return affected(res, err)
}

// LastTemplateRuns returns a person's latest run of each template, by the
// template's id.
func (s *Store) LastTemplateRuns(ctx context.Context, userID string) (map[string]*Migration, error) {
	rows, err := s.db.QueryContext(ctx, migrationSelect+` WHERE m.user_id = ? AND m.template_id IS NOT NULL AND m.started_at =
		(SELECT MAX(x.started_at) FROM migrations x WHERE x.template_id = m.template_id AND x.user_id = m.user_id)`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*Migration{}
	for rows.Next() {
		m, err := scanMigration(rows)
		if err != nil {
			return nil, err
		}
		out[m.TemplateID] = m
	}
	return out, rows.Err()
}
