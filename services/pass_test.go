package services

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli"
	"github.com/webtor-io/claims-provider/models"
)

func u32(v uint32) *uint32  { return &v }
func strp(s string) *string { return &s }

func TestApplyPass(t *testing.T) {
	exp := time.Date(2027, 1, 12, 1, 0, 0, 0, time.UTC)

	t.Run("no paid row", func(t *testing.T) {
		c := &models.Claims{}
		if err := applyPass(c, passRow{}); err != nil {
			t.Fatal(err)
		}
		if c.PaidTierID == nil || *c.PaidTierID != 0 || c.Pass != nil || c.PassExpiresAt != nil || c.PassEndedAt != nil {
			t.Fatalf("got %+v", c)
		}
	})
	t.Run("pays bronze", func(t *testing.T) {
		c := &models.Claims{}
		if err := applyPass(c, passRow{PaidTierID: u32(1)}); err != nil {
			t.Fatal(err)
		}
		if c.PaidTierID == nil || *c.PaidTierID != 1 {
			t.Fatalf("PaidTierID = %v", c.PaidTierID)
		}
	})
	t.Run("live pass", func(t *testing.T) {
		c := &models.Claims{}
		err := applyPass(c, passRow{PassTierID: u32(3), PassExpiresAt: &exp, Live: true, TierName: strp("gold"),
			DownloadRate: u64(300), VaultPoints: u64(1000), EmbedNoAds: true, SiteNoAds: true})
		if err != nil {
			t.Fatal(err)
		}
		p := c.Pass
		if p == nil || p.TierID != 3 || p.TierName != "gold" || p.DownloadRate == nil || *p.DownloadRate != 300 ||
			p.VaultPoints == nil || *p.VaultPoints != 1000 || !p.EmbedNoAds || !p.SiteNoAds {
			t.Fatalf("Pass = %+v", p)
		}
		if c.PassExpiresAt == nil || !c.PassExpiresAt.Equal(exp) || c.PassEndedAt != nil {
			t.Fatalf("got %+v", c)
		}
	})
	t.Run("ended", func(t *testing.T) {
		c := &models.Claims{}
		if err := applyPass(c, passRow{PassTierID: u32(2), PassExpiresAt: &exp}); err != nil {
			t.Fatal(err)
		}
		if c.PassEndedAt == nil || !c.PassEndedAt.Equal(exp) || c.Pass != nil || c.PassExpiresAt != nil {
			t.Fatalf("got %+v", c)
		}
	})
	t.Run("tier row gone", func(t *testing.T) {
		c := &models.Claims{}
		err := applyPass(c, passRow{PaidTierID: u32(1), PassTierID: u32(9), PassExpiresAt: &exp, Live: true})
		if err == nil || !strings.Contains(err.Error(), "tier 9") {
			t.Fatalf("err = %v", err)
		}
		if c.PaidTierID != nil || c.Pass != nil || c.PassExpiresAt != nil || c.PassEndedAt != nil {
			t.Fatalf("c touched: %+v", c)
		}
	})
}

func TestQueryPassPG(t *testing.T) {
	db := testPG(t)
	execSQLFile(t, db, "testdata/pass.sql")
	mustExec := func(q string, params ...interface{}) {
		t.Helper()
		if _, err := db.Exec(q, params...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO public.tier (tier_id, name, download_rate, vault_points, embed_noads, site_noads) VALUES
		(0,'free',NULL,NULL,false,false), (1,'bronze',10,NULL,false,false),
		(2,'silver',50,250,true,true), (3,'gold',NULL,1000,true,true)`)
	n := 0
	link := func(addr string, tier int, exp time.Time, revoked bool) {
		t.Helper()
		n++
		var rev interface{}
		if revoked {
			rev = time.Now()
		}
		mustExec(`INSERT INTO pass.link (link_id, code, giver_payer_key, giver_user_id, giver_tier_id, pass_tier_id, pass_days,
			expires_at, redeemed_at, recipient_fp, pass_expires_at, revoked_at)
			VALUES (gen_random_uuid(), ?, 'patreon:1', 'u1', 3, ?, 30, now() + interval '30 days', now(), pass.fp(?), ?, ?)`,
			fmt.Sprintf("code%d", n), tier, addr, exp, rev)
	}
	now := time.Now()
	day := 24 * time.Hour
	link("friend@example.test", 3, now.Add(5*day), false)
	link("ended@example.test", 2, now.Add(-3*day), false)
	link("old@example.test", 2, now.Add(-15*day), false)
	link("revoked@example.test", 2, now.Add(5*day), true)
	link("orphan@example.test", 9, now.Add(5*day), false)
	mustExec(`INSERT INTO pass.paid_stub VALUES ('payer@example.test', '777', 1, 'patreon:777')`)

	read := func(src, key string) (*models.Claims, error) {
		c := &models.Claims{}
		r, err := queryPass(context.Background(), db, src, key)
		if err != nil {
			return nil, err
		}
		return c, applyPass(c, r)
	}
	paid := func(c *models.Claims) uint32 {
		if c.PaidTierID == nil {
			t.Fatal("PaidTierID nil")
		}
		return *c.PaidTierID
	}

	c, err := read(lookupSourceEmail, " Friend@Example.TEST ")
	if err != nil {
		t.Fatal(err)
	}
	if c.Pass == nil || c.Pass.TierName != "gold" || c.Pass.DownloadRate != nil || c.Pass.VaultPoints == nil ||
		*c.Pass.VaultPoints != 1000 || c.PassExpiresAt == nil || paid(c) != 0 {
		t.Fatalf("padded mixed-case: %+v", c)
	}
	c, err = read(lookupSourceEmail, "ended@example.test")
	if err != nil || c.PassEndedAt == nil || c.Pass != nil || c.PassExpiresAt != nil {
		t.Fatalf("ended 3d: %+v %v", c, err)
	}
	for _, a := range []string{"old@example.test", "revoked@example.test"} {
		c, err = read(lookupSourceEmail, a)
		if err != nil || c.Pass != nil || c.PassExpiresAt != nil || c.PassEndedAt != nil {
			t.Fatalf("%s: %+v %v", a, c, err)
		}
	}
	if _, err = read(lookupSourceEmail, "orphan@example.test"); err == nil {
		t.Fatal("tier row gone: want an error")
	}
	c, err = read(lookupSourceEmail, "payer@example.test")
	if err != nil || paid(c) != 1 {
		t.Fatalf("payer by address: %+v %v", c, err)
	}
	c, err = read(lookupSourcePatreonID, "777")
	if err != nil || paid(c) != 1 || c.Pass != nil {
		t.Fatalf("payer by patreon id: %+v %v", c, err)
	}
	c, err = read(lookupSourcePatreonID, "friend@example.test")
	if err != nil || c.Pass != nil || c.PassExpiresAt != nil {
		t.Fatalf("patreon key sees a pass: %+v %v", c, err)
	}

	mustExec(`DROP SCHEMA pass CASCADE`)
	if _, err = queryPass(context.Background(), db, lookupSourceEmail, "friend@example.test"); err == nil {
		t.Fatal("missing schema must be an error")
	}
}

// Every Get test builds its own Store, so only this test fails when a context
// read is not wired.
func TestNewStoreWiresTheContextReads(t *testing.T) {
	set := flag.NewFlagSet("t", flag.ContinueOnError)
	for _, f := range RegisterStoreFlags(nil) {
		f.Apply(set)
	}
	st := NewStore(cli.NewContext(nil, set, nil), nil)
	if st.pass == nil {
		t.Error("NewStore does not wire the friends pass read")
	}
	if st.period == nil {
		t.Error("NewStore does not wire the tier period read")
	}
	if st.trial == nil {
		t.Error("NewStore does not wire the past trial read")
	}
	if st.trials == nil {
		t.Error("NewStore does not create the trial cache")
	}
	if st.terms == nil || st.termsCache == nil {
		t.Error("NewStore does not wire the trial terms read")
	}
}
