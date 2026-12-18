package services

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/go-pg/pg/v10"
)

var snapshotGrant = regexp.MustCompile(`(?m)^GRANT .*$`)

// testPG connects to the throwaway database CLAIMS_TEST_PG points at and
// loads the schema: testdata/schema.sql plus the snapshot in
// CLAIMS_TEST_SNAPSHOT. Skips without both variables.
func testPG(t *testing.T) *pg.DB {
	t.Helper()
	url, snap := os.Getenv("CLAIMS_TEST_PG"), os.Getenv("CLAIMS_TEST_SNAPSHOT")
	if url == "" {
		t.Skip("CLAIMS_TEST_PG not set")
	}
	if snap == "" {
		t.Skip("CLAIMS_TEST_SNAPSHOT not set")
	}
	opt, err := pg.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(opt.Database, "_test") {
		t.Fatalf("refusing database %q: its name must end in _test", opt.Database)
	}
	db := pg.Connect(opt)
	t.Cleanup(func() { _ = db.Close() })
	execSQLFile(t, db, "testdata/schema.sql")

	b, err := os.ReadFile(snap)
	if err != nil {
		t.Fatal(err)
	}
	// ponytail: the snapshot runs as one script with GRANTs and CONCURRENTLY cut; split it by statement if it grows something else a test database refuses.
	sql := snapshotGrant.ReplaceAllString(string(b), "")
	sql = strings.ReplaceAll(sql, "INDEX CONCURRENTLY", "INDEX")
	if _, err := db.Exec(sql); err != nil {
		t.Fatalf("%s: %v", snap, err)
	}
	return db
}

func execSQLFile(t *testing.T, db *pg.DB, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if _, err := db.Exec(string(b)); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func TestPGHarness(t *testing.T) {
	db := testPG(t)
	if _, err := db.Exec(`INSERT INTO public.tier (tier_id, name) VALUES (0, 'free')`); err != nil {
		t.Fatal(err)
	}
	var name string
	if _, err := db.QueryOne(pg.Scan(&name), `SELECT tier_name FROM public.get_member_claims_by_email('nobody@example.test')`); err != nil {
		t.Fatal(err)
	}
	if name != "free" {
		t.Fatalf("tier_name = %q, want free", name)
	}
}
