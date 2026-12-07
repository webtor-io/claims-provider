package services

import (
	"context"
	"strings"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
)

// TierAccountAllowed says whether an account may get a tier from the tier
// command: only an address under the reserved .invalid TLD (RFC 2606). No
// mail reaches such an address and the identity providers return real ones,
// so only someone with the identity core inside the cluster can sign in as
// it — the command cannot change the tier of a real user, nor touch the
// manual tiers given to people.
func TierAccountAllowed(email string) bool {
	at := strings.LastIndexByte(email, '@')
	return at > 0 && strings.HasSuffix(strings.ToLower(email[at+1:]), ".invalid")
}

// SetTier gives email the tier named tier until until, by its row in
// manual.member; the tier "free" deletes the row. It returns the tier the
// claims now resolve to. A running server sees the change when its cache
// entry expires (STORE_CACHE_EXPIRE).
func SetTier(ctx context.Context, db *pg.DB, email, tier string, until time.Time) (string, error) {
	email = strings.ToLower(email)
	if !TierAccountAllowed(email) {
		return "", errors.Errorf("%s is not a technical account: only addresses under .invalid", email)
	}
	if tier == "free" {
		if _, err := db.ExecContext(ctx, `delete from manual.member where email = ?`, email); err != nil {
			return "", errors.Wrap(err, "failed to delete the manual tier")
		}
	} else {
		var id int
		if _, err := db.QueryOneContext(ctx, pg.Scan(&id), `select tier_id from public.tier where name = ?`, tier); err != nil {
			return "", errors.Wrapf(err, "no tier %q", tier)
		}
		if _, err := db.ExecContext(ctx, `insert into manual.member (email, tier_id, expire_at) values (?, ?, ?)
			on conflict (email) do update set tier_id = excluded.tier_id, expire_at = excluded.expire_at`, email, id, until); err != nil {
			return "", errors.Wrap(err, "failed to write the manual tier")
		}
	}
	var name string
	if _, err := db.QueryOneContext(ctx, pg.Scan(&name), `select tier_name from public.get_member_claims_by_email(?)`, email); err != nil {
		return "", errors.Wrap(err, "failed to read the claims back")
	}
	return name, nil
}
