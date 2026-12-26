package services

import (
	"context"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	"github.com/urfave/cli"
	"github.com/webtor-io/claims-provider/models"
	cs "github.com/webtor-io/common-services"
	"github.com/webtor-io/lazymap"
)

const (
	storeCacheConcurrencyFlag = "store-cache-concurrency"
	storeCacheExpireFlag      = "store-cache-expire"
	storeCacheErrorExpireFlag = "store-cache-error-expire"
	storeCacheCapacityFlag    = "store-cache-capacity"
	storeDBTimeoutFlag        = "store-db-timeout"
)

// RegisterStoreFlags registers CLI flags/env vars for tuning the store/cache behavior.
func RegisterStoreFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.IntFlag{
			Name:   storeCacheConcurrencyFlag,
			Usage:  "maximum concurrent cache builders",
			Value:  10,
			EnvVar: "STORE_CACHE_CONCURRENCY",
		},
		cli.DurationFlag{
			Name:   storeCacheExpireFlag,
			Usage:  "cache expiration for successful entries (e.g. 60s, 5m)",
			Value:  60 * time.Second,
			EnvVar: "STORE_CACHE_EXPIRE",
		},
		cli.DurationFlag{
			Name:   storeCacheErrorExpireFlag,
			Usage:  "cache expiration for error entries (e.g. 10s)",
			Value:  10 * time.Second,
			EnvVar: "STORE_CACHE_ERROR_EXPIRE",
		},
		cli.IntFlag{
			Name:   storeCacheCapacityFlag,
			Usage:  "cache capacity (max entries)",
			Value:  1000,
			EnvVar: "STORE_CACHE_CAPACITY",
		},
		cli.DurationFlag{
			Name:   storeDBTimeoutFlag,
			Usage:  "database query timeout (e.g. 5s)",
			Value:  5 * time.Second,
			EnvVar: "STORE_DB_TIMEOUT",
		},
	)
}

type Store struct {
	*lazymap.LazyMap[*models.Claims]
	pg               *cs.PG
	dbTimeout        time.Duration
	fetch            func(ctx context.Context, email string) (*models.Claims, error)
	fetchByPatreonID func(ctx context.Context, patreonID string) (*models.Claims, error)
	// Context reads run after the tier lookup (see addContext); nil means no reads.
	pass, period, trial contextPart
	// idx is the state of the patreon.message lookup indexes the period and
	// trial reads need. A failed catalog check counts as part=period, a
	// missing or invalid index on the trial read as part=trial.
	idx indexGuard
	// periods keeps read periods by src:key (see cachedPeriod); nil reads every time.
	periods *lazymap.LazyMap[*periodEntry]
	// trials keeps trial reads by src:key (see trialFor); nil reads every time.
	trials *lazymap.LazyMap[bool]
	// terms reads the trial terms of a tier (see Terms); nil means no reads.
	terms func(ctx context.Context, tierID uint32) ([]models.TierTrial, error)
	// termsCache keeps them by tier.
	termsCache *lazymap.LazyMap[[]models.TierTrial]
}

func NewStore(c *cli.Context, pg *cs.PG) *Store {
	s := &Store{
		pg: pg,
		LazyMap: lazymap.New[*models.Claims](&lazymap.Config{
			Concurrency: c.Int(storeCacheConcurrencyFlag),
			Expire:      c.Duration(storeCacheExpireFlag),
			ErrorExpire: c.Duration(storeCacheErrorExpireFlag),
			Capacity:    c.Int(storeCacheCapacityFlag),
		}),
		dbTimeout:  c.Duration(storeDBTimeoutFlag),
		periods:    newPeriodCache(),
		trials:     newTrialCache(),
		termsCache: newTermsCache(c.Duration(storeCacheExpireFlag)),
	}
	s.pass = s.readPass
	s.period = s.readPeriod
	s.trial = s.readTrial
	s.terms = s.readTerms
	return s
}

// db is the live connection, or an error saying why there is none.
func (s *Store) db() (*pg.DB, error) {
	if s.pg == nil {
		return nil, errors.New("database is not initialized")
	}
	db := s.pg.Get()
	if db == nil {
		return nil, errors.New("database connection is not available")
	}
	return db, nil
}

func (s *Store) get(ctx context.Context, email string) (claims *models.Claims, err error) {
	claims = &models.Claims{}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.dbTimeout)
	defer cancel()
	_, err = db.QueryOneContext(ctx, claims, `select * from public.get_member_claims_by_email(?)`, email)
	if err != nil {
		return nil, err
	}
	return
}

func (s *Store) getByPatreonID(ctx context.Context, patreonID string) (claims *models.Claims, err error) {
	claims = &models.Claims{}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.dbTimeout)
	defer cancel()
	_, err = db.QueryOneContext(ctx, claims, `select * from public.get_member_claims_by_patreon_id(?)`, patreonID)
	if err != nil {
		return nil, err
	}
	return
}

// Forget drops the cached answers, periods and trial reads for email and
// patreonID, so the next lookups read the database.
func (s *Store) Forget(email, patreonID string) {
	s.LazyMap.Drop("email:" + email)
	if patreonID != "" {
		s.LazyMap.Drop("patreon:" + patreonID)
	}
	if s.periods != nil {
		s.periods.Drop(lookupSourceEmail + ":" + email)
		if patreonID != "" {
			s.periods.Drop(lookupSourcePatreonID + ":" + patreonID)
		}
	}
	if s.trials != nil {
		s.trials.Drop(lookupSourceEmail + ":" + email)
		if patreonID != "" {
			s.trials.Drop(lookupSourcePatreonID + ":" + patreonID)
		}
	}
}

func (s *Store) GetByEmail(ctx context.Context, email string) (claims *models.Claims, err error) {
	builder := func() (*models.Claims, error) { return s.get(ctx, email) }
	if s.fetch != nil {
		builder = func() (*models.Claims, error) { return s.fetch(ctx, email) }
	}
	lookup := instrumentLookup(lookupSourceEmail, builder)
	return s.LazyMap.Get("email:"+email, func() (*models.Claims, error) {
		c, err := lookup()
		if err == nil && c != nil && email != "" {
			s.addContext(ctx, c, lookupSourceEmail, email)
		}
		return c, err
	})
}

func (s *Store) GetByPatreonID(ctx context.Context, patreonID string) (claims *models.Claims, err error) {
	builder := func() (*models.Claims, error) { return s.getByPatreonID(ctx, patreonID) }
	if s.fetchByPatreonID != nil {
		builder = func() (*models.Claims, error) { return s.fetchByPatreonID(ctx, patreonID) }
	}
	lookup := instrumentLookup(lookupSourcePatreonID, builder)
	return s.LazyMap.Get("patreon:"+patreonID, func() (*models.Claims, error) {
		c, err := lookup()
		if err == nil && c != nil {
			s.addContext(ctx, c, lookupSourcePatreonID, patreonID)
		}
		return c, err
	})
}
