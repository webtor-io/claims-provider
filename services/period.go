package services

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/claims-provider/models"
	"github.com/webtor-io/lazymap"
)

// patreonAttrs are the data.attributes of a Patreon message that the period
// and declined rules read. A JSON null leaves the zero value: an empty date is
// an unknown date, a nil amount an unknown amount (not 0).
type patreonAttrs struct {
	Email                        string `json:"email"`
	PatronStatus                 string `json:"patron_status"`
	NextChargeDate               string `json:"next_charge_date"`
	LastChargeDate               string `json:"last_charge_date"`
	LastChargeStatus             string `json:"last_charge_status"`
	PledgeRelationshipStart      string `json:"pledge_relationship_start"`
	IsGifted                     bool   `json:"is_gifted"`
	WillPayAmountCents           *int64 `json:"will_pay_amount_cents"`
	PledgeCadence                *int   `json:"pledge_cadence"`
	CampaignLifetimeSupportCents int64  `json:"campaign_lifetime_support_cents"`
}

// patreonMessage is the last message of a patron.
type patreonMessage struct {
	Event     string
	CreatedAt time.Time
	Attrs     patreonAttrs
}

// periodRow is one row of the candidates query: a patreon.member row of any
// tier, or a live manual/billing row of the key's tier.
type periodRow struct {
	Source     string     `pg:"source"`
	TierID     uint32     `pg:"tier_id"`
	UserID     string     `pg:"user_id"`
	Trial      bool       `pg:"trial"`
	ExpireAt   *time.Time `pg:"expire_at"`
	Suppressed bool       `pg:"suppressed"`
}

// parseChargeDate reads a Patreon date. Patreon sends RFC 3339 with
// milliseconds ("2026-09-09T00:00:00.000+00:00"); anything else unparseable
// is an unknown date (nil), never a zero time.
func parseChargeDate(raw string) *time.Time {
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return &t
		}
	}
	return nil
}

// patreonPeriod is the period a patron's last message promises. Every date
// must be after now, otherwise there is no honest date and State is "".
// Without a message, a gifted pledge, an unknown amount or an unknown charge
// date there is no date either: "next charge" would be a lie there.
func patreonPeriod(m *patreonMessage, trial bool, trialDays int, now time.Time) models.Period {
	p := models.Period{Source: "patreon"}
	dated := func(state string, at *time.Time) models.Period {
		if at != nil && at.After(now) {
			p.State, p.At = state, at
		}
		return p
	}
	if m == nil || m.Attrs.IsGifted {
		return p
	}
	a := m.Attrs
	if trial {
		prs := parseChargeDate(a.PledgeRelationshipStart)
		if trialDays <= 0 || prs == nil {
			return p
		}
		end := prs.AddDate(0, 0, trialDays)
		return dated("trial", &end)
	}
	ncd := parseChargeDate(a.NextChargeDate)
	if a.PatronStatus != "active_patron" || a.WillPayAmountCents == nil || ncd == nil {
		return p
	}
	// Patreon often follows a pledge delete with an update that keeps the
	// pledge but pays 0: the amount marks a cancel as much as the event does.
	if *a.WillPayAmountCents == 0 || m.Event == "members:pledge:delete" {
		cadence := 1
		if a.PledgeCadence != nil {
			cadence = *a.PledgeCadence
		}
		// The window of patreon.member_src: the member row goes once the
		// message is older than the cadence + 5 days. Keep in step with patreon.member_src.
		// ponytail: Go normalizes month ends forward (Jan 31 + 1 month = Mar 3; PG clamps to Feb 28); the window wins only when the cadence is missing — clamp if that ever matters
		end := m.CreatedAt.AddDate(0, cadence, 5)
		if ncd.Before(end) {
			end = *ncd
		}
		return dated("cancelled", &end)
	}
	return dated("renewing", ncd)
}

// rowPeriod is the period of a manual or crypto row: expire_at is the exact
// moment the tier goes. Manual without it never ends and has no date.
func rowPeriod(r periodRow) models.Period {
	if r.ExpireAt == nil {
		return models.Period{Source: r.Source}
	}
	state := "fixed"
	if r.Source == "crypto" {
		state = "prepaid"
	}
	return models.Period{Source: r.Source, State: state, At: r.ExpireAt}
}

// periodCandidates keeps the rows that can give the key's tier, as
// public.claim does: a Patreon row of that tier that no manual row
// suppresses. Manual and crypto rows come filtered by tier from the query.
// member: the person has a patreon.member row of any tier.
func periodCandidates(rows []periodRow, tierID uint32) (cands []periodRow, member bool) {
	for _, r := range rows {
		if r.Source != "patreon" {
			cands = append(cands, r)
			continue
		}
		member = true
		if r.TierID == tierID && !r.Suppressed {
			cands = append(cands, r)
		}
	}
	return cands, member
}

// periodRank orders periods by how long they hold the tier: manual without
// an end, then a renewing pledge, then a Patreon tier without an honest date,
// then any dated end. 0: no candidate (or no period).
func periodRank(p *models.Period) int {
	switch {
	case p == nil || p.Source == "":
		return 0
	case p.State == "" && p.Source == "manual":
		return 4
	case p.State == "renewing":
		return 3
	case p.State == "":
		return 2
	default:
		return 1
	}
}

// betterPeriod reports whether a holds the tier longer than b; within a rank
// the later At wins. Strict: on a tie the period seen first stays.
func betterPeriod(a, b *models.Period) bool {
	ra, rb := periodRank(a), periodRank(b)
	if ra != rb {
		return ra > rb
	}
	return ra > 0 && a.At != nil && (b.At == nil || a.At.After(*b.At))
}

// declinedOf is the declined payment of a patron's last message m, shown
// only while the tier may still come back by itself: the charge failed
// (Declined or Fraud) within 31 days, the pledge is neither deleted nor at 0,
// and no manual row suppresses the Patreon tier. viaEmail: the patron was
// found by the key's address, so the tier would come back to that address
// only if the message carries it too.
func declinedOf(m *patreonMessage, uid, keyEmail string, viaEmail, suppressed bool, now time.Time) *models.Declined {
	if m == nil || suppressed {
		return nil
	}
	a := m.Attrs
	if a.PatronStatus != "declined_patron" || m.Event == "members:delete" || m.Event == "members:pledge:delete" ||
		a.WillPayAmountCents == nil || *a.WillPayAmountCents <= 0 ||
		(a.LastChargeStatus != "Declined" && a.LastChargeStatus != "Fraud") {
		return nil
	}
	lcd := parseChargeDate(a.LastChargeDate)
	if lcd == nil || now.Sub(*lcd) > 31*24*time.Hour {
		return nil
	}
	if viaEmail && !strings.EqualFold(a.Email, keyEmail) {
		return nil
	}
	charge := "first"
	if a.CampaignLifetimeSupportCents > 0 {
		charge = "renewal"
	}
	return &models.Declined{Charge: charge, PatreonUserID: uid}
}

// indexCheckInterval is how often the index guard rereads the catalog.
const indexCheckInterval = 10 * time.Minute

// indexState says which lookup indexes on patreon.message exist and are
// valid: message_user_id_idx (the lookup by Patreon id) and
// message_member_email_lower_idx (the lookup by email). Without its index a
// lookup reads the whole table.
type indexState struct{ userID, email bool }

// indexGuard caches the indexState of a Store. The zero value is ready.
type indexGuard struct {
	mu        sync.Mutex
	state     atomic.Pointer[indexState]
	checkedAt atomic.Int64 // UnixNano of the last check that counts
}

// get returns the last index state, nil while there is none yet. It checks
// at first use and then at most once per indexCheckInterval. It never waits:
// the builder that takes the lock runs the check within its own budget, the
// others get the last state. A failed check is counted and logged here and
// keeps the previous state: it never turns into "on" or resets "on" to "off".
func (g *indexGuard) get(ctx context.Context, check func(context.Context) (indexState, error)) *indexState {
	st := g.state.Load()
	// No "st != nil" here: retrying while there is no result is decided in
	// one place, the checkedAt store below.
	if time.Since(time.Unix(0, g.checkedAt.Load())) < indexCheckInterval {
		return st
	}
	if !g.mu.TryLock() {
		return st
	}
	defer g.mu.Unlock()
	ns, err := check(ctx)
	if err != nil {
		claimsContextErrorsTotal.WithLabelValues(contextPartPeriod).Inc()
		log.WithError(err).WithField("part", contextPartPeriod).Warn("claims context index check failed")
		if st != nil {
			// A previous state holds until the next interval; without one
			// the next builder checks again.
			g.checkedAt.Store(time.Now().UnixNano())
		}
		return st
	}
	if !ns.email {
		log.Warn("payment-declined lookup by email off: index missing or invalid")
	}
	g.state.Store(&ns)
	g.checkedAt.Store(time.Now().UnixNano())
	return &ns
}

// indexesSQL reads the validity of both lookup indexes from the catalog.
// to_regclass alone would pass an index a failed CONCURRENTLY build left
// invalid, hence indisvalid.
const indexesSQL = `SELECT coalesce((SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass('patreon.message_user_id_idx')), false),
       coalesce((SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass('patreon.message_member_email_lower_idx')), false)`

// readIndexes is the check behind indexGuard.
func readIndexes(ctx context.Context, db *pg.DB) (indexState, error) {
	var st indexState
	if _, err := db.QueryOneContext(ctx, pg.Scan(&st.userID, &st.email), indexesSQL); err != nil {
		return indexState{}, errors.Wrap(err, "failed to read the message index state")
	}
	return st, nil
}

// periodCandidatesSQL (query 1) reads the rows that can give a key its tier,
// with the branches of public.claim: any manual row with the exact address
// suppresses the Patreon row, manual and billing rows reach a patreon: key
// through the Patreon row's address. ?0 is the key's address, ?1 its Patreon
// id, ?2 its tier; the side of the other key is NULL and matches nothing.
const periodCandidatesSQL = `WITH pm AS (
  SELECT user_id, email, tier_id, trial FROM patreon."member"
  WHERE user_id = ?1 OR lower(email) = lower(?0)          -- member_user_id_unique, member_email_lower_idx
)
SELECT 'patreon' AS source, pm.tier_id, pm.user_id, pm.trial, NULL::timestamptz AS expire_at,
       EXISTS (SELECT 1 FROM manual."member" mm WHERE mm.email = pm.email) AS suppressed
  FROM pm
UNION ALL
SELECT 'manual', mm.tier_id, NULL, false, mm.expire_at, false FROM manual."member" mm
 WHERE mm.tier_id = ?2 AND (mm.expire_at > now() OR mm.expire_at IS NULL)
   AND (lower(mm.email) = lower(?0) OR mm.email IN (SELECT email FROM pm WHERE user_id = ?1))
UNION ALL
SELECT 'crypto', bm.tier_id, NULL, false, bm.expire_at, false FROM billing."member" bm
 WHERE bm.tier_id = ?2 AND bm.expire_at > now()
   AND (lower(bm.email) = lower(?0) OR lower(bm.email) IN (SELECT lower(email) FROM pm WHERE user_id = ?1));`

// lastMessageSQL (query 2) is the last message of Patreon user ?0. The
// MATERIALIZED filter keeps the planner off a backward scan of created_at_idx.
const lastMessageSQL = `WITH h AS MATERIALIZED (
  SELECT created_at, event, payload FROM patreon.message
  WHERE patreon.message_user_id(payload) = ?0               -- message_user_id_idx
)
SELECT event, created_at, payload->'data'->'attributes' AS attrs
  FROM h ORDER BY created_at DESC LIMIT 1;`

// patronByEmailSQL (query 3) is the Patreon user id of the last message with
// address ?0. The expression matches message_member_email_lower_idx exactly.
const patronByEmailSQL = `WITH c AS MATERIALIZED (
  SELECT created_at, payload FROM patreon.message
  WHERE lower(payload->'data'->'attributes'->>'email') = lower(?0)   -- message_member_email_lower_idx
)
SELECT patreon.message_user_id(payload) FROM c
 WHERE patreon.message_user_id(payload) IS NOT NULL
 ORDER BY created_at DESC LIMIT 1;`

// trialDaysSQL is the trial length of a tier, 0 without one.
const trialDaysSQL = `SELECT coalesce(max(trial_days), 0) FROM public.price WHERE tier_id = ?`

// manualByEmailSQL: a manual row with the exact address suppresses the
// Patreon tier, as in public.claim.
const manualByEmailSQL = `SELECT EXISTS (SELECT 1 FROM manual."member" WHERE email = ?)`

var (
	// errNoIndexState: the first index check has no result yet.
	errNoIndexState = errors.New("message index state not read yet")
	// A lookup without its index would read the whole table.
	errNoUserIDIndex = errors.New("patreon.message_user_id_idx missing or invalid")
	errNoEmailIndex  = errors.New("patreon.message_member_email_lower_idx missing or invalid")
)

// readPeriod is the period part of the context reads (see addContext).
func (s *Store) readPeriod(ctx context.Context, c *models.Claims, src, key string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return s.cachedPeriod(ctx, db, c, src, key, time.Now())
}

// periodCacheExpire is how long a read period is kept per key. The claims
// cache lasts a minute and nearly every Get misses it, while the period
// rarely changes without the tier: these reads are 1–3 database round trips
// on each miss. What changes it is answered by Forget (a fresh lookup after
// a webhook event or a Patreon link), by another tier of the key, or by its
// moment passing; another pod's copy can lag up to this long, but only the
// wording of the same date (next charge or end).
const periodCacheExpire = 10 * time.Minute

// periodEntry is a read period of a key and the tier it was read for.
type periodEntry struct {
	tierID   uint32
	period   *models.Period
	declined *models.Declined
}

// stale: read for another tier, or its moment has come.
func (e *periodEntry) stale(tierID uint32, now time.Time) bool {
	return e.tierID != tierID || (e.period != nil && e.period.At != nil && !e.period.At.After(now))
}

func newPeriodCache() *lazymap.LazyMap[*periodEntry] {
	return lazymap.New[*periodEntry](&lazymap.Config{Expire: periodCacheExpire, Capacity: 10000})
}

// cachedPeriod is periodFor through the period cache; a Store without one
// reads every time. Errors and the unknown index state are not kept.
func (s *Store) cachedPeriod(ctx context.Context, db *pg.DB, c *models.Claims, src, key string, now time.Time) error {
	if s.periods == nil {
		return s.periodFor(ctx, db, c, src, key, now)
	}
	build := func() (*periodEntry, error) {
		r := &models.Claims{TierID: c.TierID}
		if err := s.periodFor(ctx, db, r, src, key, now); err != nil {
			return nil, err
		}
		if r.PeriodFailed {
			return nil, errNoIndexState
		}
		return &periodEntry{tierID: r.TierID, period: r.Period, declined: r.Declined}, nil
	}
	k := src + ":" + key
	e, err := s.periods.Get(k, build)
	if err == nil && e.stale(c.TierID, now) {
		s.periods.Drop(k)
		e, err = s.periods.Get(k, build)
	}
	if errors.Is(err, errNoIndexState) {
		c.PeriodFailed = true
		return nil
	}
	if err != nil {
		return err
	}
	c.Period, c.Declined = e.period, e.declined
	return nil
}

// periodFor reads the period of the key's tier when it is paid, the declined
// Patreon payment when it is free, and sets c.Period and c.Declined in one
// step at the end: an error leaves both nil. While the first index check
// runs in another builder, a read that needs an index is unknown
// (PeriodFailed) but not counted: it is no failure of the database.
func (s *Store) periodFor(ctx context.Context, db *pg.DB, c *models.Claims, src, key string, now time.Time) error {
	var (
		p   *models.Period
		d   *models.Declined
		err error
	)
	if c.TierID > 0 {
		p, err = s.tierPeriod(ctx, db, c.TierID, src, key, now)
	} else {
		d, err = s.declined(ctx, db, src, key, now)
	}
	if errors.Is(err, errNoIndexState) {
		c.PeriodFailed = true
		return nil
	}
	if err != nil {
		return err
	}
	c.Period, c.Declined = p, d
	return nil
}

// tierPeriod is the best period among the candidates of the key's tier. It is
// never nil: without a candidate it carries only PatreonMember.
func (s *Store) tierPeriod(ctx context.Context, db *pg.DB, tierID uint32, src, key string, now time.Time) (*models.Period, error) {
	var addr, pid interface{} // untyped nil renders as NULL
	if src == lookupSourcePatreonID {
		pid = key
	} else {
		addr = key
	}
	var rows []periodRow
	if _, err := db.QueryContext(ctx, &rows, periodCandidatesSQL, addr, pid, tierID); err != nil {
		return nil, errors.Wrap(err, "failed to read the tier period candidates")
	}
	cands, member := periodCandidates(rows, tierID)
	best := &models.Period{}
	for _, r := range cands {
		var p models.Period
		if r.Source == "patreon" {
			m, err := s.lastMessage(ctx, db, r.UserID)
			if err != nil {
				return nil, err
			}
			days := 0
			if r.Trial {
				if _, err := db.QueryOneContext(ctx, pg.Scan(&days), trialDaysSQL, r.TierID); err != nil {
					return nil, errors.Wrap(err, "failed to read the trial length")
				}
			}
			p = patreonPeriod(m, r.Trial, days, now)
		} else {
			p = rowPeriod(r)
		}
		if betterPeriod(&p, best) {
			best = &p
		}
	}
	best.PatreonMember = member
	return best, nil
}

// declined is the declined payment of the key's patron: the key itself on a
// patreon: key, the patron of the last message with the key's address on an
// email: key. The lookup by address runs only on a valid index; without one
// there is no notice and no failure (the index guard warns).
func (s *Store) declined(ctx context.Context, db *pg.DB, src, key string, now time.Time) (*models.Declined, error) {
	uid := key
	viaEmail := src != lookupSourcePatreonID
	if viaEmail {
		st, err := s.messageIndexes(ctx, db)
		if err != nil || !st.email {
			return nil, err
		}
		_, err = db.QueryOneContext(ctx, pg.Scan(&uid), patronByEmailSQL, key)
		if errors.Is(err, pg.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, errors.Wrap(err, "failed to find the patron by email")
		}
	}
	m, err := s.lastMessage(ctx, db, uid)
	if err != nil || m == nil {
		return nil, err
	}
	suppressed := false
	// A patron without an address matches no manual row (NULL in public.claim).
	if m.Attrs.Email != "" {
		if _, err := db.QueryOneContext(ctx, pg.Scan(&suppressed), manualByEmailSQL, m.Attrs.Email); err != nil {
			return nil, errors.Wrap(err, "failed to read the manual row of the patron")
		}
	}
	return declinedOf(m, uid, key, viaEmail, suppressed, now), nil
}

// messageIndexes is the state of the message lookup indexes, errNoIndexState
// while the first check has no result.
func (s *Store) messageIndexes(ctx context.Context, db *pg.DB) (*indexState, error) {
	st := s.idx.get(ctx, func(ctx context.Context) (indexState, error) { return readIndexes(ctx, db) })
	if st == nil {
		return nil, errNoIndexState
	}
	return st, nil
}

// lastMessage is the last message of Patreon user uid, nil without one. It
// does not run without its index: it would read the whole table.
func (s *Store) lastMessage(ctx context.Context, db *pg.DB, uid string) (*patreonMessage, error) {
	st, err := s.messageIndexes(ctx, db)
	if err != nil {
		return nil, err
	}
	if !st.userID {
		return nil, errNoUserIDIndex
	}
	var m patreonMessage
	var attrs string // go-pg reads []byte as bytea hex, which is no JSON
	_, err = db.QueryOneContext(ctx, pg.Scan(&m.Event, &m.CreatedAt, &attrs), lastMessageSQL, uid)
	if errors.Is(err, pg.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrap(err, "failed to read the last patreon message")
	}
	// No attributes leave every field unknown: no date, no notice.
	if attrs != "" {
		if err := json.Unmarshal([]byte(attrs), &m.Attrs); err != nil {
			return nil, errors.Wrap(err, "failed to parse the last patreon message")
		}
	}
	return &m, nil
}
