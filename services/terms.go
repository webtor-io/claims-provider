package services

import (
	"context"
	"fmt"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	"github.com/webtor-io/claims-provider/models"
	"github.com/webtor-io/lazymap"
)

const termsSQL = `SELECT kind, resources, days, max_gb, rate FROM public.tier_trial
  WHERE tier_id = ? AND enabled ORDER BY kind`

func queryTerms(ctx context.Context, db *pg.DB, tierID uint32) ([]models.TierTrial, error) {
	var ts []models.TierTrial
	if _, err := db.QueryContext(ctx, &ts, termsSQL, tierID); err != nil {
		return nil, errors.Wrap(err, "failed to read the trial terms")
	}
	return ts, nil
}

func (s *Store) readTerms(ctx context.Context, tierID uint32) ([]models.TierTrial, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	return queryTerms(ctx, db, tierID)
}

// newTermsCache keeps terms per tier, not per person, so a fresh lookup
// (Forget) leaves them. Errors are kept too: every Get asks for terms, and a
// broken table would otherwise cost each of them a query and a log line.
func newTermsCache(expire time.Duration) *lazymap.LazyMap[[]models.TierTrial] {
	return lazymap.New[[]models.TierTrial](&lazymap.Config{
		Expire:      expire,
		ErrorExpire: 10 * time.Second,
		StoreErrors: true,
	})
}

// Terms is what the tier lets an account try free. It never fails the answer:
// an error, a timeout or a panic of the read is counted once and leaves the
// tier without terms until the next read. The slice belongs to the cache.
func (s *Store) Terms(ctx context.Context, tierID uint32) []models.TierTrial {
	if s.terms == nil {
		return nil
	}
	// A read may take the whole contextBudget whatever the caller has left.
	// Refused before the cache: it would keep the error for the tier's others.
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < contextBudget {
		s.contextFailed(nil, "tier", contextPartTerms, errNoTimeLeft, nil)
		return nil
	}
	ts, _ := s.termsCache.Get(strconv.FormatUint(uint64(tierID), 10), func() (ts []models.TierTrial, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
				s.contextFailed(nil, "tier", contextPartTerms, err, debug.Stack())
			}
		}()
		// Not the caller's cancellation or deadline: the result is everyone's.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), contextBudget)
		defer cancel()
		if ts, err = s.terms(ctx, tierID); err != nil {
			s.contextFailed(nil, "tier", contextPartTerms, err, nil)
			return nil, err
		}
		return ts, nil
	})
	return ts
}
