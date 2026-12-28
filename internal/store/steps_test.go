package store

import (
	"database/sql"
	_ "embed"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// version5 is what schema.sql was in version 5, from which every upgrade starts. It never changes.
//
//go:embed testdata/version5.sql
var version5 string

// madeUpSteps come after the real ones in tests. None of them works twice.
var madeUpSteps = []string{
	`ALTER TABLE reviews ADD COLUMN place TEXT NOT NULL DEFAULT 'unknown'`,
	`CREATE TABLE places (name TEXT PRIMARY KEY, reviews INTEGER NOT NULL) STRICT;
	INSERT INTO places SELECT place, count(*) FROM reviews GROUP BY place -- a comment at the end`,
	`CREATE INDEX reviews_by_place ON reviews (place);
	UPDATE places SET reviews = reviews + 100`,
}

// layout is a schema without what makes no difference: comments, white space and the order of its parts.
func layout(t *testing.T, db *sql.DB) []string {
	t.Helper()

	rows := must[*sql.Rows](t)(db.QueryContext(t.Context(),
		"SELECT type || ' ' || name || ': ' || coalesce(sql, '') FROM sqlite_schema ORDER BY type, name"))
	defer func() { _ = rows.Close() }()

	var parts []string

	for rows.Next() {
		var part string
		if err := rows.Scan(&part); err != nil {
			t.Fatal(err)
		}

		part = regexp.MustCompile(`--[^\n]*`).ReplaceAllString(part, "")
		part = regexp.MustCompile(`\s+`).ReplaceAllString(part, " ")
		parts = append(parts, regexp.MustCompile(` ?([(),]) ?`).ReplaceAllString(part, "$1"))
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	return parts
}

func number(t *testing.T, db *sql.DB, query string) int {
	t.Helper()

	var n int
	if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

// writeDatabase makes a database without the store, and returns its path.
func writeDatabase(t *testing.T, dir, statements string) string {
	t.Helper()

	path := filepath.Join(dir, file)
	db := must[*sql.DB](t)(sql.Open("sqlite", path))

	if _, err := db.ExecContext(t.Context(), statements); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	return path
}

func openWithSteps(t *testing.T, dir string, steps []string) *Store {
	t.Helper()

	s := must[*Store](t)(openWith(t.Context(), dir, schema, steps))

	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	return s
}

// TestSchema upgrades a database of version 5 with the real steps. It ends with the tables that a new one gets from
// schema.sql.
func TestSchema(t *testing.T) {
	dir := t.TempDir()
	writeDatabase(t, dir, version5+"; PRAGMA user_version = 5")

	upgraded, created := open(t, dir), open(t, t.TempDir())

	if got, want := layout(t, upgraded.db), layout(t, created.db); !slices.Equal(got, want) {
		t.Errorf("the upgraded database has\n%s\na new one has\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	for name, s := range map[string]*Store{"upgraded": upgraded, "new": created} {
		if got := number(t, s.db, "PRAGMA user_version"); got != oldestVersion+len(steps) {
			t.Errorf("the %s database has the version %d", name, got)
		}
	}
}

// TestUpgrade takes a database through several steps, in one go and one at a time. Each step runs once and in its order,
// and the reviews are still there.
func TestUpgrade(t *testing.T) {
	for name, stops := range map[string][]int{"in one go": {3}, "one at a time": {1, 2, 3}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			finish(t, begin(t, open(t, dir), new(change(1)), false), Ending{Outcome: OutcomeDone})

			for _, stop := range append(stops, 3) { // the last one again, with nothing left to do
				s := openWithSteps(t, dir, slices.Concat(steps, madeUpSteps[:stop]))

				if got := number(t, s.db, "PRAGMA user_version"); got != oldestVersion+len(steps)+stop {
					t.Errorf("after %d steps: got the version %d", stop, got)
				}

				if known := must[[]KnownChange](t)(s.Changes(t.Context())); len(known) != 1 {
					t.Errorf("after %d steps: got the changes %+v", stop, known)
				}
			}

			s := openWithSteps(t, dir, slices.Concat(steps, madeUpSteps))
			if got := number(t, s.db, "SELECT reviews FROM places WHERE name = 'unknown'"); got != 101 {
				t.Errorf("the steps counted %d reviews", got)
			}
		})
	}
}

// TestUpgradeFails has a step that fails after it changed something. The database stays as the step before left it, and
// a step that works takes it on from there.
func TestUpgradeFails(t *testing.T) {
	dir := t.TempDir()
	before := open(t, dir)
	finish(t, begin(t, before, new(change(1)), false), Ending{Outcome: OutcomeDone})

	good := slices.Concat(steps, madeUpSteps[:1])
	bad := slices.Concat(good, []string{
		"CREATE TABLE half (id INTEGER) STRICT; DELETE FROM reviews; INSERT INTO nowhere VALUES (1)",
	})

	_, err := openWith(t.Context(), dir, schema, bad)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, file)) ||
		!strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("got %v", err)
	}

	if got := number(t, before.db, "PRAGMA user_version"); got != oldestVersion+len(good) {
		t.Errorf("got the version %d", got)
	}

	if got := number(t, before.db, "SELECT count(*) FROM reviews"); got != 1 {
		t.Errorf("got %d reviews", got)
	}

	want := layout(t, before.db)
	if strings.Contains(strings.Join(want, "\n"), "half") {
		t.Errorf("a part of the failed step is left: %s", want)
	}

	if got := layout(t, openWithSteps(t, dir, good).db); !slices.Equal(got, want) {
		t.Errorf("got the tables %s, want %s", got, want)
	}

	after := openWithSteps(t, dir, slices.Concat(steps, madeUpSteps))
	if got := number(t, after.db, "SELECT reviews FROM places"); got != 101 {
		t.Errorf("the steps counted %d reviews", got)
	}
}

// TestUpgradeTogether lets several processes open an earlier database at the same time. One upgrades it, and all of them
// go on, also a review that has had the database open since before the upgrade.
func TestUpgradeTogether(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	running := begin(t, s, nil, false)

	const processes = 4

	runTogether(t, "upgrade", dir, processes, func() {
		for range helperReviews {
			if err := running.AddRun(t.Context(), onKey(1)); err != nil {
				t.Error(err)
			}
		}
	})

	if got := number(t, s.db, "PRAGMA user_version"); got != oldestVersion+len(steps)+len(madeUpSteps) {
		t.Errorf("got the version %d", got)
	}

	if err := running.AddRun(t.Context(), onKey(1)); err != nil {
		t.Error(err)
	}

	finish(t, running, Ending{Outcome: OutcomeDone})
	finish(t, begin(t, s, new(change(1)), false), Ending{Outcome: OutcomeDone})

	if got := must[[]Usage](t)(s.UsageSince(t.Context(), time.Time{})); len(got) != 1 ||
		got[0].Runs != (processes+1)*helperReviews+1 {
		t.Errorf("got the usage %+v", got)
	}
}

// TestOpenOtherVersion refuses a database that is newer than lgta, or too old to upgrade, and leaves it as it is. Only
// the user of an old one is told to delete it.
func TestOpenOtherVersion(t *testing.T) {
	for name, test := range map[string]struct {
		statements    string
		version       int
		want, wantNot string
	}{
		"newer": {
			version5 + "; PRAGMA user_version = 99", 99, `run "lgta update"`, "delete",
		},
		"too old": {
			"CREATE TABLE changes (id INTEGER); PRAGMA user_version = 4", 4, "delete this file", "lgta update",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeDatabase(t, dir, test.statements)

			tables := func() []string {
				db := must[*sql.DB](t)(sql.Open("sqlite", path))
				defer func() { _ = db.Close() }()

				if got := number(t, db, "PRAGMA user_version"); got != test.version {
					t.Errorf("got the version %d", got)
				}

				return layout(t, db)
			}
			before := tables()

			_, err := Open(t.Context(), dir)
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), test.want) ||
				strings.Contains(err.Error(), test.wantNot) {
				t.Errorf("got %v", err)
			}

			if after := tables(); !slices.Equal(after, before) {
				t.Errorf("got the tables %s, want %s", after, before)
			}
		})
	}
}

// TestEarlierStatements upgrades a database while an lgta that made version 5 has it open for a review. What that lgta
// saves still works, before the upgrade and after it, and what it does not save is unknown and not zero.
func TestEarlierStatements(t *testing.T) {
	dir := t.TempDir()
	path := writeDatabase(t, dir, version5+"; PRAGMA user_version = 5")

	db := must[*sql.DB](t)(sql.Open("sqlite", path))
	defer func() { _ = db.Close() }()

	exec := func(statement string, values ...any) {
		t.Helper()

		if _, err := db.ExecContext(t.Context(), statement, values...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	begin := func(lock string) {
		t.Helper()
		exec(`INSERT INTO changes (url, forge, repo, number, title, state) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (url) DO UPDATE SET title = excluded.title, state = excluded.state`,
			change(1).URL, "github", "octo/app", 1, "Add search", "open")
		exec(
			`INSERT INTO reviews (config, change_id, dry_run, head, started, outcome, lock) VALUES (?, ?, ?, ?, ?, ?, ?)
			RETURNING id`,
			"work",
			1,
			false,
			"1111",
			1000,
			OutcomeRunning,
			lock,
		)
	}
	addRun := func(review int) {
		t.Helper()
		exec(`INSERT INTO runs (review_id, role, reviewer, agent, model, auth, input_tokens, cache_read_tokens,
				cache_write_tokens, output_tokens, cost_usd, seconds, finished)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			review, "reviewer", "flash", "pi", "deepseek/flash", "api-key", 10, 20, 30, 40, 0.5, 1.5, 2000)
	}
	finish := func(review int) {
		t.Helper()
		exec(`UPDATE reviews SET
				finished = ?, outcome = ?, head = coalesce(nullif(?, ''), head), merge_base = ?, round = ?, result = ?,
				error = ?, review_url = ?, report = ?
			WHERE id = ?`, 3000, OutcomeDone, "", "2222", 1, "No findings", "", "", `{"findings":[]}`, review)
	}

	begin("a")
	addRun(1)

	s := open(t, dir)

	addRun(1)
	finish(1)
	begin("b")
	addRun(2)
	finish(2)
	begin("c")
	exec("UPDATE reviews SET outcome = ? WHERE lock = ? AND outcome = ?", OutcomeCrashed, "c", OutcomeRunning)
	exec("DELETE FROM reviews WHERE id = ?", 3)

	for query, want := range map[string]int{
		`SELECT count(*) FROM reviews WHERE outcome = 'done' AND lgta_version = '' AND lines_added IS NULL
			AND lines_removed IS NULL AND reviewed_lines_added IS NULL AND reviewed_lines_removed IS NULL`: 2,
		"SELECT count(*) FROM runs WHERE effort IS NULL AND focus IS NULL AND reported_model = ''": 3,
	} {
		if got := number(t, s.db, query); got != want {
			t.Errorf("%s: got %d, want %d", query, got, want)
		}
	}

	// It reads its own reviews and those of the later lgta alike.
	recording := beginWith(t, s, "work", new(change(1)), false)
	if err := recording.AddRun(t.Context(), onKey(0.5)); err != nil {
		t.Fatal(err)
	}

	if got := number(t, db, `SELECT count(*) FROM (
		SELECT config, reviewer, role, agent, model, auth, count(*), sum(input_tokens), sum(cache_read_tokens),
			sum(cache_write_tokens), sum(output_tokens), sum(cost_usd), count(*) - count(cost_usd), sum(seconds)
		FROM runs JOIN reviews ON reviews.id = review_id WHERE runs.finished >= 0
		GROUP BY config, reviewer, role, agent, model, auth)`); got != 1 {
		t.Errorf("the runs of one reviewer are in %d groups", got)
	}
}
