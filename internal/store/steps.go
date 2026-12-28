package store

// oldestVersion is the version of the database that the first step upgrades. lgta refuses earlier ones.
const oldestVersion = 5

// steps are the SQL that upgrades the database of an earlier lgta, each by one version. A change of the tables is a step
// at the end and the same change in schema.sql, with new columns after the others of their table.
//
// Never edit or remove a step that has been committed: databases that had it do not run it again.
//
// An earlier lgta can have the database open for a running review. So its statements have to work after a step too: what
// they use stays, and a new column has a default. A step runs in a transaction, with foreign keys turned on.
var steps = []string{
	`ALTER TABLE reviews ADD COLUMN lgta_version TEXT NOT NULL DEFAULT '';
	ALTER TABLE reviews ADD COLUMN lines_added INTEGER;
	ALTER TABLE reviews ADD COLUMN lines_removed INTEGER;
	ALTER TABLE reviews ADD COLUMN reviewed_lines_added INTEGER;
	ALTER TABLE reviews ADD COLUMN reviewed_lines_removed INTEGER;
	ALTER TABLE runs ADD COLUMN effort TEXT;
	ALTER TABLE runs ADD COLUMN focus TEXT;
	ALTER TABLE runs ADD COLUMN reported_model TEXT NOT NULL DEFAULT ''`,
}
