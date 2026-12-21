package services

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/claims-provider/models"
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
