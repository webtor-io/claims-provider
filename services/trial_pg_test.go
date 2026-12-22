package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/webtor-io/claims-provider/models"
)

// trialOf runs the past trial read on a free key with a fresh Store: the
// index guard caches its state per Store.
func trialOf(t *testing.T, db *pg.DB, src, key string) (*models.Claims, error) {
	t.Helper()
	c := &models.Claims{}
	return c, (&Store{}).trialFor(context.Background(), db, c, src, key)
}

func TestTrialPG_ByEmailAndByPatreonID(t *testing.T) {
	db := periodPG(t)
	now := time.Now()
	// t1: a trial long ago, a paid pledge later — the last message carries no trial.
	pgMessage(t, db, "t1", "members:create", now.Add(-60*pgDay), map[string]any{"email": "t1@example.test", "is_free_trial": true})
	pgMessage(t, db, "t1", "members:update", now.Add(-pgDay), renewingAttrs("t1@example.test", now.Add(20*pgDay)))
	// t2: paid history and no trial — check 8 would refuse it, this read must not.
	pgMessage(t, db, "t2", "members:update", now.Add(-pgDay), map[string]any{"email": "t2@example.test",
		"is_free_trial": false, "campaign_lifetime_support_cents": 500, "currently_entitled_amount_cents": 500})
	// t3: a trial without an address, found only by the Patreon id.
	pgMessage(t, db, "t3", "members:create", now.Add(-10*pgDay), map[string]any{"is_free_trial": true})
	for _, tc := range []struct {
		name, src, key string
		want           bool
	}{
		{"trial then paid, by email", lookupSourceEmail, "t1@example.test", true},
		{"mixed-case address", lookupSourceEmail, "T1@Example.TEST", true},
		{"trial then paid, by id", lookupSourcePatreonID, "t1", true},
		{"paid history only, by email", lookupSourceEmail, "t2@example.test", false},
		{"paid history only, by id", lookupSourcePatreonID, "t2", false},
		{"no address, by id", lookupSourcePatreonID, "t3", true},
		{"unknown address", lookupSourceEmail, "nobody@example.test", false},
		{"unknown id", lookupSourcePatreonID, "nobody", false},
	} {
		c, err := trialOf(t, db, tc.src, tc.key)
		if err != nil || c.HadTrial != tc.want {
			t.Errorf("%s: had trial %v err %v, want %v", tc.name, c.HadTrial, err, tc.want)
		}
	}
}

// Without its index a key's read fails and is counted by addContext; it never reads the whole table.
func TestTrialPG_IndexMissing(t *testing.T) {
	db := periodPG(t)
	pgMessage(t, db, "t1", "members:create", time.Now().Add(-pgDay), map[string]any{"email": "t1@example.test", "is_free_trial": true})
	if c, err := trialOf(t, db, lookupSourceEmail, "t1@example.test"); err != nil || !c.HadTrial {
		t.Fatalf("control: with the index by email: had trial %v err %v, want true", c.HadTrial, err)
	}

	pgExec(t, db, `DROP INDEX patreon.message_member_email_lower_idx`)
	if c, err := trialOf(t, db, lookupSourceEmail, "t1@example.test"); err == nil || !strings.Contains(err.Error(), "message_member_email_lower_idx") || c.HadTrial {
		t.Errorf("email index missing, by email: had trial %v err %v, want the missing index", c.HadTrial, err)
	}
	if c, err := trialOf(t, db, lookupSourcePatreonID, "t1"); err != nil || !c.HadTrial {
		t.Errorf("email index missing, by id: had trial %v err %v, want true", c.HadTrial, err)
	}

	pgExec(t, db, `DROP INDEX patreon.message_user_id_idx`)
	if c, err := trialOf(t, db, lookupSourcePatreonID, "t1"); err == nil || !strings.Contains(err.Error(), "message_user_id_idx") || c.HadTrial {
		t.Errorf("user id index missing, by id: had trial %v err %v, want the missing index", c.HadTrial, err)
	}
}

// trialQueries counts the trial history queries a database runs.
type trialQueries struct{ n *int }

func (h trialQueries) BeforeQuery(ctx context.Context, e *pg.QueryEvent) (context.Context, error) {
	if q, _ := e.Query.(string); q == trialByEmailSQL || q == trialByPatreonIDSQL {
		*h.n++
	}
	return ctx, nil
}

func (trialQueries) AfterQuery(context.Context, *pg.QueryEvent) error { return nil }

// The trial read is kept per key for periodCacheExpire: a second read in the
// window does not query, Forget reads both keys again.
func TestTrialPG_CachedUntilForget(t *testing.T) {
	db := periodPG(t)
	var n int
	db.AddQueryHook(trialQueries{&n})
	s := testStore()
	s.trials = newTrialCache()
	keys := []struct{ src, key string }{{lookupSourceEmail, "c1@example.test"}, {lookupSourcePatreonID, "c1"}}
	read := func(want bool, queries int) {
		t.Helper()
		for _, k := range keys {
			c := &models.Claims{}
			if err := s.trialFor(context.Background(), db, c, k.src, k.key); err != nil || c.HadTrial != want {
				t.Fatalf("%s %s: had trial %v err %v, want %v", k.src, k.key, c.HadTrial, err, want)
			}
		}
		if n != queries {
			t.Fatalf("trial queries = %d, want %d", n, queries)
		}
	}

	read(false, 2)
	pgMessage(t, db, "c1", "members:create", time.Now(), map[string]any{"email": "c1@example.test", "is_free_trial": true})
	read(false, 2) // cached: no query, the old answer
	s.Forget("c1@example.test", "c1")
	read(true, 4)
}
