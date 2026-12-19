package services

import (
	"context"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	"github.com/webtor-io/claims-provider/models"
)

// passSQL reads, for one key, who really pays (pass.paid_tier; no row = does not
// pay) and the friends pass of the address: one row per fingerprint, live or
// ended within 14 days, with the facts of its own tier (pass_tier_id of the
// link). The patreon key passes a NULL address, which matches no link.
const passSQL = `
SELECT p.tier_id AS paid_tier_id,
       l.pass_tier_id, l.pass_expires_at, coalesce(l.pass_expires_at > now(), false) AS live,
       t.name AS tier_name, t.download_rate, t.vault_points,
       coalesce(t.embed_noads, false) AS embed_noads, coalesce(t.site_noads, false) AS site_noads
  FROM (SELECT 1) one
  LEFT JOIN pass.paid_tier(?0, ?1) p ON true
  LEFT JOIN pass.link l ON l.recipient_fp = pass.fp(?0)
       AND l.pass_expires_at > now() - interval '14 days'
       AND l.revoked_at IS NULL
  LEFT JOIN public.tier t ON t.tier_id = l.pass_tier_id`

type passRow struct {
	PaidTierID    *uint32    `pg:"paid_tier_id"`
	PassTierID    *uint32    `pg:"pass_tier_id"`
	PassExpiresAt *time.Time `pg:"pass_expires_at"`
	Live          bool       `pg:"live"`
	TierName      *string    `pg:"tier_name"`
	DownloadRate  *uint64    `pg:"download_rate"`
	VaultPoints   *uint64    `pg:"vault_points"`
	EmbedNoAds    bool       `pg:"embed_noads"`
	SiteNoAds     bool       `pg:"site_noads"`
}

func queryPass(ctx context.Context, db *pg.DB, src, key string) (passRow, error) {
	var addr, pid interface{} // untyped nil renders as NULL
	if src == lookupSourcePatreonID {
		pid = key
	} else {
		addr = key
	}
	var r passRow
	if _, err := db.QueryOneContext(ctx, &r, passSQL, addr, pid); err != nil {
		return passRow{}, errors.Wrap(err, "failed to read the friends pass")
	}
	return r, nil
}

// applyPass checks first and assigns after: all fields of c or none.
func applyPass(c *models.Claims, r passRow) error {
	var pass *models.Claims
	if r.PassExpiresAt != nil && r.Live {
		if r.TierName == nil {
			return errors.Errorf("friends pass tier %d is not in public.tier", *r.PassTierID)
		}
		pass = &models.Claims{TierID: *r.PassTierID, TierName: *r.TierName, DownloadRate: r.DownloadRate,
			VaultPoints: r.VaultPoints, EmbedNoAds: r.EmbedNoAds, SiteNoAds: r.SiteNoAds}
	}
	paid := uint32(0)
	if r.PaidTierID != nil {
		paid = *r.PaidTierID
	}
	c.PaidTierID = &paid
	c.Pass, c.PassExpiresAt, c.PassEndedAt = nil, nil, nil
	switch {
	case pass != nil:
		c.Pass, c.PassExpiresAt = pass, r.PassExpiresAt
	case r.PassExpiresAt != nil:
		c.PassEndedAt = r.PassExpiresAt
	}
	return nil
}

func (s *Store) readPass(ctx context.Context, c *models.Claims, src, key string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	r, err := queryPass(ctx, db, src, key)
	if err != nil {
		return err
	}
	return applyPass(c, r)
}
