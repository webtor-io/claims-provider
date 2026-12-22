package services

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/webtor-io/claims-provider/models"
	"github.com/webtor-io/lazymap"
)

const pgDay = 24 * time.Hour

// periodPG is a reset database with the tiers (0 free, 1 bronze, 2 silver,
// 3 gold) and a 7-day trial on silver. The tests change the schema and do
// not run in parallel.
func periodPG(t *testing.T) *pg.DB {
	t.Helper()
	db := testPG(t)
	pgExec(t, db, `INSERT INTO public.tier (tier_id, name) VALUES (0, 'free'), (1, 'bronze'), (2, 'silver'), (3, 'gold')`)
	pgExec(t, db, `INSERT INTO public.price (tier_id, period_days, trial_days) VALUES (2, 30, 7), (2, 365, 0)`)
	return db
}

func pgExec(t *testing.T, db *pg.DB, q string, params ...interface{}) {
	t.Helper()
	if _, err := db.Exec(q, params...); err != nil {
		t.Fatal(err)
	}
}

// pgMember inserts a patreon.member row; an empty email is NULL.
func pgMember(t *testing.T, db *pg.DB, uid, email string, tier int, trial bool) {
	t.Helper()
	pgExec(t, db, `INSERT INTO patreon."member" (user_id, email, tier_id, trial) VALUES (?, NULLIF(?, ''), ?, ?)`, uid, email, tier, trial)
}

// pgManual inserts a manual.member row; a nil expireAt never ends.
func pgManual(t *testing.T, db *pg.DB, email string, tier int, expireAt *time.Time) {
	t.Helper()
	var exp interface{}
	if expireAt != nil {
		exp = *expireAt
	}
	pgExec(t, db, `INSERT INTO manual."member" (email, tier_id, expire_at) VALUES (?, ?, ?)`, email, tier, exp)
}

func pgBilling(t *testing.T, db *pg.DB, email string, tier int, expireAt time.Time) {
	t.Helper()
	pgExec(t, db, `INSERT INTO billing."member" (email, tier_id, expire_at) VALUES (?, ?, ?)`, email, tier, expireAt)
}

// pgMessage inserts a Patreon webhook message of patron uid.
func pgMessage(t *testing.T, db *pg.DB, uid, event string, created time.Time, attrs map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"data":     map[string]any{"attributes": attrs},
		"included": []any{map[string]any{"type": "user", "id": uid}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pgExec(t, db, `INSERT INTO patreon.message (payload, event, created_at) VALUES (?, ?, ?)`, string(payload), event, created)
}

// renewingAttrs is an active monthly pledge that next charges at ncd.
func renewingAttrs(email string, ncd time.Time) map[string]any {
	return map[string]any{"email": email, "patron_status": "active_patron", "will_pay_amount_cents": 500,
		"pledge_cadence": 1, "next_charge_date": patreonTime(ncd), "last_charge_status": "Paid"}
}

// declinedAttrs is a renewal charge that failed at lcd.
func declinedAttrs(email string, lcd time.Time) map[string]any {
	return map[string]any{"email": email, "patron_status": "declined_patron", "will_pay_amount_cents": 500,
		"pledge_cadence": 1, "last_charge_status": "Declined", "last_charge_date": patreonTime(lcd),
		"campaign_lifetime_support_cents": 1000}
}

// claimsOf is the record of a key as the store builds it: the key's own
// get_member_claims_* function.
func claimsOf(t *testing.T, db *pg.DB, src, key string) *models.Claims {
	t.Helper()
	fn := "get_member_claims_by_email"
	if src == lookupSourcePatreonID {
		fn = "get_member_claims_by_patreon_id"
	}
	c := &models.Claims{}
	if _, err := db.QueryOne(c, `select * from public.`+fn+`(?)`, key); err != nil {
		t.Fatal(err)
	}
	return c
}

// periodOf runs the period read on c with a fresh Store: the index guard
// caches its state per Store.
func periodOf(t *testing.T, db *pg.DB, c *models.Claims, src, key string) *models.Claims {
	t.Helper()
	if err := (&Store{}).periodFor(context.Background(), db, c, src, key, time.Now()); err != nil {
		t.Fatalf("%s %s: %v", src, key, err)
	}
	return c
}

func TestPeriodPG_ParityWithClaimFunctions(t *testing.T) {
	db := periodPG(t)
	now := time.Now().Truncate(time.Second)
	// Patreon silver.
	pgMember(t, db, "p1", "p1@example.test", 2, false)
	pgMessage(t, db, "p1", "members:update", now.Add(-pgDay), renewingAttrs("p1@example.test", now.Add(20*pgDay)))
	// Patreon gold, suppressed by a manual silver with the exact address.
	pgMember(t, db, "p2", "p2@example.test", 3, false)
	pgManual(t, db, "p2@example.test", 2, nil)
	// Manual gold, reached on the patreon key through the Patreon row's address.
	pgMember(t, db, "p3", "p3@example.test", 1, false)
	exp3 := now.Add(10 * pgDay)
	pgManual(t, db, "p3@example.test", 3, &exp3)
	// Crypto under another case of the address.
	pgBilling(t, db, "Cr@Example.TEST", 2, now.Add(20*pgDay))
	// Patreon bronze without an address.
	pgMember(t, db, "p5", "", 1, false)

	for _, tc := range []struct {
		src, key      string
		tier          uint32
		source, state string
		member        bool
	}{
		{lookupSourceEmail, "p1@example.test", 2, "patreon", "renewing", true},
		{lookupSourcePatreonID, "p1", 2, "patreon", "renewing", true},
		{lookupSourceEmail, "p2@example.test", 2, "manual", "", true},
		{lookupSourcePatreonID, "p2", 2, "manual", "", true},
		{lookupSourcePatreonID, "p3", 3, "manual", "fixed", true},
		{lookupSourceEmail, "cr@example.test", 2, "crypto", "prepaid", false},
		{lookupSourcePatreonID, "p5", 1, "patreon", "", true},
	} {
		c := periodOf(t, db, claimsOf(t, db, tc.src, tc.key), tc.src, tc.key)
		p := c.Period
		if c.TierID != tc.tier || p == nil || p.Source != tc.source || p.State != tc.state || p.PatreonMember != tc.member || c.PeriodFailed {
			t.Errorf("%s %s: tier %d period %+v failed %v, want tier %d {%s %q member %v}",
				tc.src, tc.key, c.TierID, p, c.PeriodFailed, tc.tier, tc.source, tc.state, tc.member)
		}
	}
}

// A manual or billing row of another tier must not lend its date to the
// key's tier.
func TestPeriodPG_ForeignTierIsNoCandidate(t *testing.T) {
	db := periodPG(t)
	now := time.Now().Truncate(time.Second)
	pgBilling(t, db, "f1@example.test", 3, now.Add(20*pgDay))
	pgManual(t, db, "f1@example.test", 2, nil)
	exp := now.Add(10 * pgDay)
	pgManual(t, db, "f2@example.test", 3, &exp)
	pgBilling(t, db, "f2@example.test", 2, now.Add(20*pgDay))

	c := periodOf(t, db, claimsOf(t, db, lookupSourceEmail, "f1@example.test"), lookupSourceEmail, "f1@example.test")
	if c.TierID != 3 || c.Period == nil || c.Period.Source != "crypto" || c.Period.State != "prepaid" {
		t.Errorf("billing gold + manual silver: tier %d period %+v, want gold crypto", c.TierID, c.Period)
	}
	c = periodOf(t, db, claimsOf(t, db, lookupSourceEmail, "f2@example.test"), lookupSourceEmail, "f2@example.test")
	if c.TierID != 3 || c.Period == nil || c.Period.Source != "manual" || c.Period.State != "fixed" ||
		c.Period.At == nil || !c.Period.At.Equal(exp) {
		t.Errorf("manual gold + billing silver: tier %d period %+v, want gold manual fixed at %v", c.TierID, c.Period, exp)
	}
}

// Any manual row with the address suppresses the Patreon tier, an expired
// one too (as public.claim does): no candidate is left.
func TestPeriodPG_SuppressedByExpiredManual(t *testing.T) {
	db := periodPG(t)
	now := time.Now()
	pgMember(t, db, "p6", "p6@example.test", 2, false)
	pgMessage(t, db, "p6", "members:update", now.Add(-pgDay), renewingAttrs("p6@example.test", now.Add(20*pgDay)))
	past := now.Add(-pgDay)
	pgManual(t, db, "p6@example.test", 2, &past)

	if c := claimsOf(t, db, lookupSourceEmail, "p6@example.test"); c.TierID != 0 {
		t.Fatalf("claim tier = %d, want 0: the snapshot no longer suppresses", c.TierID)
	}
	c := periodOf(t, db, &models.Claims{TierID: 2}, lookupSourceEmail, "p6@example.test")
	if !reflect.DeepEqual(c.Period, &models.Period{PatreonMember: true}) {
		t.Fatalf("period = %+v, want no candidate with PatreonMember", c.Period)
	}
}

// The manual row differs from the Patreon address in case, so it does not
// suppress it: both are candidates, and a manual tier without an end holds
// longer than a renewing pledge.
func TestPeriodPG_PerpetualManualOverPatreon(t *testing.T) {
	db := periodPG(t)
	now := time.Now()
	pgMember(t, db, "p7", "M7@example.test", 2, false)
	pgMessage(t, db, "p7", "members:update", now.Add(-pgDay), renewingAttrs("M7@example.test", now.Add(20*pgDay)))
	pgManual(t, db, "m7@example.test", 2, nil)

	c := periodOf(t, db, claimsOf(t, db, lookupSourceEmail, "m7@example.test"), lookupSourceEmail, "m7@example.test")
	if c.TierID != 2 || !reflect.DeepEqual(c.Period, &models.Period{Source: "manual", PatreonMember: true}) {
		t.Fatalf("tier %d period %+v, want silver {manual \"\" member}", c.TierID, c.Period)
	}
}

func TestPeriodPG_TwoMemberRowsOneEmail(t *testing.T) {
	db := periodPG(t)
	now := time.Now().Truncate(time.Second)
	// The cancelled one goes in first, so the row order would pick it.
	pgMember(t, db, "p8a", "p8@example.test", 2, false)
	pgMember(t, db, "p8b", "p8@example.test", 2, false)
	cancelled := renewingAttrs("p8@example.test", now.Add(10*pgDay))
	cancelled["will_pay_amount_cents"] = 0
	pgMessage(t, db, "p8a", "members:update", now.Add(-pgDay), cancelled)
	ncd := now.Add(25 * pgDay)
	pgMessage(t, db, "p8b", "members:update", now.Add(-pgDay), renewingAttrs("p8@example.test", ncd))

	c := periodOf(t, db, claimsOf(t, db, lookupSourceEmail, "p8@example.test"), lookupSourceEmail, "p8@example.test")
	if c.Period == nil || c.Period.State != "renewing" || c.Period.At == nil || !c.Period.At.Equal(ncd) {
		t.Fatalf("period = %+v, want renewing at %v", c.Period, ncd)
	}
}

func TestPeriodPG_DeclinedByIDAndByEmail(t *testing.T) {
	db := periodPG(t)
	now := time.Now()
	// The older message is active: only the last one counts.
	pgMessage(t, db, "p9", "members:update", now.Add(-40*pgDay), renewingAttrs("d9@example.test", now.Add(-10*pgDay)))
	pgMessage(t, db, "p9", "members:update", now.Add(-2*pgDay), declinedAttrs("d9@example.test", now.Add(-2*pgDay)))

	want := &models.Declined{Charge: "renewal", PatreonUserID: "p9"}
	for _, k := range []struct{ src, key string }{
		{lookupSourcePatreonID, "p9"},
		{lookupSourceEmail, "D9@Example.test"},
	} {
		c := periodOf(t, db, claimsOf(t, db, k.src, k.key), k.src, k.key)
		if c.TierID != 0 || !reflect.DeepEqual(c.Declined, want) || c.Period != nil || c.PeriodFailed {
			t.Errorf("%s %s: tier %d declined %+v period %+v failed %v, want %+v",
				k.src, k.key, c.TierID, c.Declined, c.Period, c.PeriodFailed, want)
		}
	}

	// A manual row with the patron's address suppresses the Patreon tier: it
	// would not come back by itself.
	pgMessage(t, db, "p12", "members:update", now.Add(-2*pgDay), declinedAttrs("d12@example.test", now.Add(-2*pgDay)))
	past := now.Add(-pgDay)
	pgManual(t, db, "d12@example.test", 2, &past)
	// An address without Patreon history.
	for _, k := range []struct{ src, key string }{
		{lookupSourcePatreonID, "p12"},
		{lookupSourceEmail, "nobody@example.test"},
	} {
		c := periodOf(t, db, claimsOf(t, db, k.src, k.key), k.src, k.key)
		if c.TierID != 0 || c.Declined != nil || c.PeriodFailed {
			t.Errorf("%s %s: tier %d declined %+v failed %v, want no notice", k.src, k.key, c.TierID, c.Declined, c.PeriodFailed)
		}
	}
}

// Without a valid email index the lookup by email is off: no declined
// notice, and no failure either.
func TestPeriodPG_EmailIndexInvalidOrMissing(t *testing.T) {
	db := periodPG(t)
	now := time.Now()
	pgMessage(t, db, "p9", "members:update", now.Add(-2*pgDay), declinedAttrs("d9@example.test", now.Add(-2*pgDay)))
	read := func() *models.Claims {
		t.Helper()
		return periodOf(t, db, &models.Claims{}, lookupSourceEmail, "d9@example.test")
	}
	if c := read(); c.Declined == nil {
		t.Fatal("control: with the index the declined patron is found by email")
	}

	pgExec(t, db, `DROP INDEX patreon.message_member_email_lower_idx`)
	if c := read(); c.Declined != nil || c.PeriodFailed {
		t.Errorf("index missing: declined %+v failed %v, want neither", c.Declined, c.PeriodFailed)
	}

	// A CONCURRENTLY build that fails on duplicates leaves the index invalid.
	pgMessage(t, db, "p10", "members:update", now.Add(-pgDay), map[string]any{"email": "D9@example.test"})
	if _, err := db.Exec(`CREATE UNIQUE INDEX CONCURRENTLY message_member_email_lower_idx ON patreon.message (lower(payload->'data'->'attributes'->>'email'))`); err == nil {
		t.Fatal("the unique build must fail on duplicate addresses")
	}
	if st, err := readIndexes(context.Background(), db); err != nil || st != (indexState{userID: true}) {
		t.Fatalf("index state = %+v %v, want the email index invalid", st, err)
	}
	if c := read(); c.Declined != nil || c.PeriodFailed {
		t.Errorf("index invalid: declined %+v failed %v, want neither", c.Declined, c.PeriodFailed)
	}
}

func TestPeriodPG_UserIDIndexMissing(t *testing.T) {
	db := periodPG(t)
	now := time.Now()
	pgMember(t, db, "p1", "p1@example.test", 2, false)
	pgMessage(t, db, "p1", "members:update", now.Add(-pgDay), renewingAttrs("p1@example.test", now.Add(20*pgDay)))
	pgExec(t, db, `DROP INDEX patreon.message_user_id_idx`)

	c := claimsOf(t, db, lookupSourceEmail, "p1@example.test")
	err := (&Store{}).periodFor(context.Background(), db, c, lookupSourceEmail, "p1@example.test", now)
	if err == nil || !strings.Contains(err.Error(), "message_user_id_idx") {
		t.Fatalf("err = %v, want the missing index", err)
	}
	if c.Period != nil || c.Declined != nil {
		t.Fatalf("fields set on a failed read: %+v %+v", c.Period, c.Declined)
	}
}

// A missing relation is a failure, never "nothing to show".
func TestPeriodPG_MissingRelationIsAnError(t *testing.T) {
	db := periodPG(t)
	now := time.Now().Truncate(time.Second)
	pgMember(t, db, "p11", "p11@example.test", 2, true)
	pgMessage(t, db, "p11", "members:create", now.Add(-pgDay), map[string]any{"email": "p11@example.test",
		"patron_status": "active_patron", "will_pay_amount_cents": 0, "is_free_trial": true,
		"pledge_relationship_start": patreonTime(now.Add(-pgDay))})

	c := periodOf(t, db, claimsOf(t, db, lookupSourceEmail, "p11@example.test"), lookupSourceEmail, "p11@example.test")
	if c.Period == nil || c.Period.State != "trial" || c.Period.At == nil || !c.Period.At.Equal(now.Add(6*pgDay)) {
		t.Fatalf("control: period = %+v, want a trial ending in 6 days", c.Period)
	}

	pgExec(t, db, `ALTER TABLE public.price RENAME TO price_x`)
	t.Cleanup(func() { _, _ = db.Exec(`ALTER TABLE public.price_x RENAME TO price`) })
	c = claimsOf(t, db, lookupSourceEmail, "p11@example.test")
	if err := (&Store{}).periodFor(context.Background(), db, c, lookupSourceEmail, "p11@example.test", now); err == nil {
		t.Fatal("no public.price: want an error")
	}
	if c.Period != nil {
		t.Fatalf("period set on a failed read: %+v", c.Period)
	}
}

// The queries match their index expressions. This proves only the match;
// the production plan is checked by hand before rollout.
func TestPeriodPG_PlansUseTheIndexes(t *testing.T) {
	db := periodPG(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct{ name, sql, arg, idx string }{
		{"last message", lastMessageSQL, "p1", "message_user_id_idx"},
		{"patron by email", patronByEmailSQL, "p1@example.test", "message_member_email_lower_idx"},
		{"trial by email", trialByEmailSQL, "p1@example.test", "message_member_email_lower_idx"},
		{"trial by patreon id", trialByPatreonIDSQL, "p1", "message_user_id_idx"},
	} {
		var plan pg.Strings
		if _, err := tx.Query(&plan, "EXPLAIN "+q.sql, q.arg); err != nil {
			t.Fatalf("%s: %v", q.name, err)
		}
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, q.idx) || strings.Contains(text, "created_at_idx") {
			t.Errorf("%s: plan does not use %s:\n%s", q.name, q.idx, text)
		}
	}
}

// While the first index check has no result (another builder runs it), a
// read that needs an index is a failed part without a count; it touches no
// database.
func TestPeriodFor_NoIndexStateYet(t *testing.T) {
	st := &Store{}
	st.idx.mu.Lock() // another builder is checking
	defer st.idx.mu.Unlock()
	before := periodErrors(t)
	for _, src := range []string{lookupSourceEmail, lookupSourcePatreonID} {
		c := &models.Claims{}
		if err := st.periodFor(context.Background(), nil, c, src, "x", time.Now()); err != nil || !c.PeriodFailed || c.Declined != nil {
			t.Errorf("%s: err %v failed %v declined %+v, want PeriodFailed only", src, err, c.PeriodFailed, c.Declined)
		}
	}
	if d := periodErrors(t) - before; d != 0 {
		t.Fatalf("claims_context_errors_total{part=period} +%v, want no count", d)
	}
}

// The period is kept per key for periodCacheExpire, past the 1-minute claims
// cache; a fresh lookup (Forget), another tier or a moment that has passed
// read it again.
func TestPeriodPG_CachedUntilForgetOrChange(t *testing.T) {
	db := periodPG(t)
	s := &Store{LazyMap: lazymap.New[*models.Claims](&lazymap.Config{Expire: time.Minute, Capacity: 10}), periods: newPeriodCache()}
	const email = "c1@example.test"
	day := time.Now().Add(10 * pgDay).Truncate(time.Second)
	pgManual(t, db, email, 2, &day)
	read := func(now time.Time) *models.Claims {
		t.Helper()
		c := claimsOf(t, db, lookupSourceEmail, email)
		if err := s.cachedPeriod(context.Background(), db, c, lookupSourceEmail, email, now); err != nil {
			t.Fatal(err)
		}
		return c
	}
	at := func(c *models.Claims) time.Time {
		t.Helper()
		if c.Period == nil || c.Period.At == nil {
			t.Fatalf("tier %d period %+v, want a moment", c.TierID, c.Period)
		}
		return *c.Period.At
	}
	setEnd := func(tier int, end time.Time) {
		pgExec(t, db, `UPDATE manual."member" SET tier_id = ?, expire_at = ? WHERE email = ?`, tier, end, email)
	}

	if got := at(read(time.Now())); !got.Equal(day) {
		t.Fatalf("first read %v, want %v", got, day)
	}
	setEnd(2, day.Add(5*pgDay))
	if got := at(read(time.Now())); !got.Equal(day) {
		t.Fatalf("second read %v, want the cached %v", got, day)
	}
	s.Forget(email, "")
	if got := at(read(time.Now())); !got.Equal(day.Add(5 * pgDay)) {
		t.Fatalf("after Forget %v, want %v", got, day.Add(5*pgDay))
	}
	setEnd(3, day.Add(7*pgDay))
	if c := read(time.Now()); c.TierID != 3 || !at(c).Equal(day.Add(7*pgDay)) {
		t.Fatalf("after a tier change: tier %d at %v, want gold at %v", c.TierID, at(c), day.Add(7*pgDay))
	}
	setEnd(3, day.Add(9*pgDay))
	if got := at(read(day.Add(8 * pgDay))); !got.Equal(day.Add(9 * pgDay)) {
		t.Fatalf("once the cached moment passed %v, want %v", got, day.Add(9*pgDay))
	}
}
