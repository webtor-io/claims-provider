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
	// When this key's tier renews or ends, read only when TierID > 0; the
	// declined Patreon payment, read only when TierID == 0. nil without
	// PeriodFailed: read, nothing to show.
	Period   *Period   `pg:"-"`
	Declined *Declined `pg:"-"`
	// A Patreon free trial was ever seen for this key; read only when
	// TierID == 0; false when not read or failed.
	HadTrial bool `pg:"-"`
}

// Period of a key's tier. Source: patreon | crypto | manual | "" (no candidate).
// State: renewing | cancelled | trial | prepaid | fixed | "" (no honest date);
// At is nil exactly when State is "". PatreonMember: the person has a
// patreon.member row of any tier.
type Period struct {
	Source, State string
	At            *time.Time
	PatreonMember bool
}

// TierTrial is a row of public.tier_trial: what an account of the tier may try
// free of one kind. nil MaxGB: no largest torrent set; nil Rate (Mbit/s): the
// speed is not changed.
type TierTrial struct {
	Kind      int16   `pg:"kind"` // pb.TrialKind
	Resources uint32  `pg:"resources"`
	Days      uint32  `pg:"days"`
	MaxGB     *uint32 `pg:"max_gb"`
	Rate      *uint64 `pg:"rate"`
}

// Declined is a failed Patreon charge that may still recover by itself.
// Charge: renewal | first.
type Declined struct {
	Charge, PatreonUserID string
}
