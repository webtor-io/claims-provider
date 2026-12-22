package services

import (
	"context"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	"github.com/webtor-io/claims-provider/models"
	"github.com/webtor-io/lazymap"
)

// trialByEmailSQL: a Patreon free trial was ever seen with address ?. The
// left side is message_member_email_lower_idx character for character.
const trialByEmailSQL = `SELECT EXISTS (SELECT 1 FROM patreon.message
  WHERE lower(payload->'data'->'attributes'->>'email') = lower(?)   -- message_member_email_lower_idx
    AND (payload->'data'->'attributes'->>'is_free_trial') = 'true')`

// trialByPatreonIDSQL: a Patreon free trial was ever seen for patron ?.
const trialByPatreonIDSQL = `SELECT EXISTS (SELECT 1 FROM patreon.message
  WHERE patreon.message_user_id(payload) = ?                        -- message_user_id_idx
    AND (payload->'data'->'attributes'->>'is_free_trial') = 'true')`

// readTrial is the past trial part of the context reads (see addContext). A
// paid key reads nothing: its answer is paid anyway.
func (s *Store) readTrial(ctx context.Context, c *models.Claims, src, key string) error {
	if c.TierID > 0 {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	return s.trialFor(ctx, db, c, src, key)
}

// newTrialCache keeps trial reads per key as long as periods: the history
// only grows, and a fresh lookup (Forget) reads it again; another pod's copy
// can lag up to periodCacheExpire.
func newTrialCache() *lazymap.LazyMap[bool] {
	return lazymap.New[bool](&lazymap.Config{Expire: periodCacheExpire, Capacity: 10000})
}

// trialFor sets c.HadTrial once the key's history is read, through the trial
// cache when the Store has one; an error leaves it false. While the first
// index check runs in another builder the answer is false, neither counted
// (it is no failure of the database) nor kept: errors never are.
func (s *Store) trialFor(ctx context.Context, db *pg.DB, c *models.Claims, src, key string) error {
	read := func() (bool, error) { return s.readTrialHistory(ctx, db, src, key) }
	var (
		had bool
		err error
	)
	if s.trials != nil {
		had, err = s.trials.Get(src+":"+key, read)
	} else {
		had, err = read()
	}
	if errors.Is(err, errNoIndexState) {
		return nil
	}
	if err != nil {
		return err
	}
	c.HadTrial = had
	return nil
}

// readTrialHistory reads the key's trial history, only through the key's own index.
func (s *Store) readTrialHistory(ctx context.Context, db *pg.DB, src, key string) (bool, error) {
	st, err := s.messageIndexes(ctx, db)
	if err != nil {
		return false, err
	}
	q, indexed, noIndex := trialByEmailSQL, st.email, errNoEmailIndex
	if src == lookupSourcePatreonID {
		q, indexed, noIndex = trialByPatreonIDSQL, st.userID, errNoUserIDIndex
	}
	if !indexed {
		return false, noIndex
	}
	var had bool
	if _, err := db.QueryOneContext(ctx, pg.Scan(&had), q, key); err != nil {
		return false, errors.Wrap(err, "failed to read the patreon trial history")
	}
	return had, nil
}
