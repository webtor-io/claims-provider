package models

import "time"

type Claims struct {
	tableName     struct{} `pg:",discard_unknown_columns"`
	Email         string   `pg:"email"`
	PatreonUserID string   `pg:"patreon_user_id"`
	TierID        uint32   `pg:"tier_id"`
	TierName      string   `pg:"tier_name"`
	DownloadRate  *uint64  `pg:"download_rate"`
	VaultPoints   *uint64  `pg:"vault_points"`
	EmbedNoAds    bool     `pg:"embed_noads"`
	SiteNoAds     bool     `pg:"site_noads"`

	// Friends pass and paid tier (set together by one read; nil = not read).
	// PaidTierID: 0 = does not pay. Pass != nil <=> PassExpiresAt != nil;
	// PassEndedAt only when Pass == nil (ended <= 14 days ago).
	PaidTierID    *uint32    `pg:"-"`
	PassExpiresAt *time.Time `pg:"-"`
	PassEndedAt   *time.Time `pg:"-"`
	Pass          *Claims    `pg:"-"`

	// The friends-pass part of this key's lookup did not complete.
	PassFailed bool `pg:"-"`
	// The billing-period part of this key's lookup did not complete.
	PeriodFailed bool `pg:"-"`
}
