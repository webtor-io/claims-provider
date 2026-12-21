package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
)

var (
	fpExp  = time.Date(2027, 1, 12, 1, 0, 0, 0, time.UTC)
	free   = models.Claims{TierID: 0, TierName: "free", PaidTierID: u32(0)}
	gold   = &models.Claims{TierID: 3, TierName: "gold", DownloadRate: u64(300), VaultPoints: u64(1000), EmbedNoAds: true, SiteNoAds: true}
	silver = &models.Claims{TierID: 2, TierName: "silver", DownloadRate: u64(50), VaultPoints: u64(250), EmbedNoAds: true, SiteNoAds: true}
)

func withPass(c models.Claims, p *models.Claims) *models.Claims {
	c.Pass, c.PassExpiresAt = p, &fpExp
	return &c
}

// fpGet serves the records like the cache does (copies); a nil record is a
// failed lookup.
func fpGet(t *testing.T, byEmail, byPatreon *models.Claims, req *pb.GetRequest) *pb.GetResponse {
	t.Helper()
	serve := func(r *models.Claims) (*models.Claims, error) {
		if r == nil {
			return nil, errors.New("lookup timed out")
		}
		c := *r
		return &c, nil
	}
	st := testStore()
	st.fetch = func(context.Context, string) (*models.Claims, error) { return serve(byEmail) }
	st.fetchByPatreonID = func(context.Context, string) (*models.Claims, error) { return serve(byPatreon) }
	resp, err := (&GRPC{store: st}).Get(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Context.GetPass() == nil {
		t.Fatalf("Context.pass is nil: FP sets it in every answer")
	}
	return resp
}

func tierIs(t *testing.T, tr *pb.Tier, id uint32, name string) {
	t.Helper()
	if tr == nil || tr.Id != id || tr.Name != name {
		t.Fatalf("tier = %v, want {%d %s}", tr, id, name)
	}
}

func paidIs(t *testing.T, p *pb.Pass, want uint32) {
	t.Helper()
	if p.PaidTierId == nil || *p.PaidTierId != want {
		t.Fatalf("paid_tier_id = %v, want %d", p.PaidTierId, want)
	}
}

func TestGRPCGet_PassWinsWithItsTierFacts(t *testing.T) {
	resp := fpGet(t, withPass(free, gold), nil, &pb.GetRequest{Email: "friend@example.test"})
	p := resp.Context.GetPass()
	tierIs(t, resp.Context.Tier, 3, "gold")
	if *resp.Claims.Connection.Rate != 300 || *resp.Claims.Vault.Points != 1000 || !resp.Claims.Embed.NoAds || !resp.Claims.Site.NoAds {
		t.Fatalf("claims are not the pass tier's: %v", resp.Claims)
	}
	if !p.GetExpiresAt().AsTime().Equal(fpExp) {
		t.Fatalf("expires_at = %v", p.GetExpiresAt())
	}
	tierIs(t, p.GetRealTier(), 0, "free")
	paidIs(t, p, 0)
	if p.GetEndedAt() != nil || p.GetUnknown() {
		t.Fatalf("ended_at/unknown set: %v", p)
	}
}

func TestGRPCGet_PassOverPatreonBronze(t *testing.T) {
	bronze := &models.Claims{TierID: 1, TierName: "bronze", PatreonUserID: "pat_1", PaidTierID: u32(1)}
	resp := fpGet(t, withPass(free, silver), bronze, &pb.GetRequest{Email: "friend@example.test", PatreonUserId: "pat_1"})
	p := resp.Context.GetPass()
	tierIs(t, resp.Context.Tier, 2, "silver")
	if resp.Context.PatreonUserId != "pat_1" {
		t.Fatalf("patreon_user_id = %q", resp.Context.PatreonUserId)
	}
	paidIs(t, p, 1)
	tierIs(t, p.GetRealTier(), 1, "bronze")
}

func TestGRPCGet_PassDoesNotBeatTheSameTier(t *testing.T) {
	pat := &models.Claims{TierID: 2, TierName: "silver", PatreonUserID: "pat_1", DownloadRate: u64(51), PaidTierID: u32(2)}
	resp := fpGet(t, withPass(free, silver), pat, &pb.GetRequest{Email: "friend@example.test", PatreonUserId: "pat_1"})
	p := resp.Context.GetPass()
	tierIs(t, resp.Context.Tier, 2, "silver")
	if *resp.Claims.Connection.Rate != 51 {
		t.Fatalf("rate = %d, want the Patreon record's 51", *resp.Claims.Connection.Rate)
	}
	if p.GetExpiresAt() != nil || p.GetRealTier() != nil {
		t.Fatalf("pass fields set without a win: %v", p)
	}
	paidIs(t, p, 2)
}

// A pass of the same tier does not win, so it does not hide the period of
// the tier the person pays for.
func TestGRPCGet_SameTierPassKeepsThePeriod(t *testing.T) {
	at := time.Now().Add(30 * 24 * time.Hour)
	pat := *silver
	pat.PatreonUserID, pat.PaidTierID = "pat_1", u32(2)
	pat.Period = &models.Period{Source: "patreon", State: "renewing", At: &at, PatreonMember: true}
	resp := fpGet(t, withPass(pat, silver), nil, &pb.GetRequest{Email: "friend@example.test"})
	if e := resp.Context.GetPass().GetExpiresAt(); e != nil {
		t.Fatalf("pass expires_at = %v, want none: the pass did not win", e)
	}
	tp := resp.Context.GetTierPeriod()
	if tp.GetState() != "renewing" || !tp.GetAt().AsTime().Equal(at) {
		t.Fatalf("tier_period = %v, want renewing at %v", tp, at)
	}
}

func TestGRPCGet_PassOverManualBronze(t *testing.T) {
	resp := fpGet(t, withPass(models.Claims{TierID: 1, TierName: "bronze", PaidTierID: u32(0)}, silver), nil, &pb.GetRequest{Email: "friend@example.test"})
	p := resp.Context.GetPass()
	tierIs(t, resp.Context.Tier, 2, "silver")
	tierIs(t, p.GetRealTier(), 1, "bronze")
	paidIs(t, p, 0)
}

func TestGRPCGet_PassEndedAt(t *testing.T) {
	ended := time.Now().Add(-72 * time.Hour)
	f := free
	f.PassEndedAt = &ended
	p := fpGet(t, &f, nil, &pb.GetRequest{Email: "friend@example.test"}).Context.GetPass()
	if !p.GetEndedAt().AsTime().Equal(ended) {
		t.Fatalf("ended_at = %v, want %v", p.GetEndedAt(), ended)
	}
	b := models.Claims{TierID: 1, TierName: "bronze", PaidTierID: u32(1), PassEndedAt: &ended}
	if p := fpGet(t, &b, nil, &pb.GetRequest{Email: "friend@example.test"}).Context.GetPass(); p.GetEndedAt() != nil {
		t.Fatalf("ended_at set with a paid tier: %v", p.GetEndedAt())
	}
}

func TestGRPCGet_PassUnknown(t *testing.T) {
	req := &pb.GetRequest{Email: "friend@example.test"}
	preq := &pb.GetRequest{Email: "friend@example.test", PatreonUserId: "pat_1"}
	bronze := models.Claims{TierID: 1, TierName: "bronze", PatreonUserID: "pat_1", PaidTierID: u32(1)}
	t.Run("pass part failed", func(t *testing.T) {
		f := free
		f.PassFailed, f.PaidTierID = true, nil
		resp := fpGet(t, &f, nil, req)
		p := resp.Context.GetPass()
		if !p.GetUnknown() || p.PaidTierId != nil {
			t.Fatalf("pass = %v, want unknown without paid_tier_id", p)
		}
		tierIs(t, resp.Context.Tier, 0, "free")
	})
	t.Run("email record failed, patreon bronze", func(t *testing.T) {
		resp := fpGet(t, nil, &bronze, preq)
		p := resp.Context.GetPass()
		tierIs(t, resp.Context.Tier, 1, "bronze")
		if !p.GetUnknown() || p.PaidTierId != nil {
			t.Fatalf("pass = %v, want unknown without paid_tier_id", p)
		}
	})
	t.Run("patreon pass part failed", func(t *testing.T) {
		b := bronze
		b.PassFailed, b.PaidTierID = true, nil
		f := free
		p := fpGet(t, &f, &b, preq).Context.GetPass()
		if p.GetUnknown() || p.PaidTierId != nil {
			t.Fatalf("pass = %v, want known pass but no paid_tier_id", p)
		}
	})
	t.Run("pass wins, patreon record failed", func(t *testing.T) {
		resp := fpGet(t, withPass(free, silver), nil, preq)
		p := resp.Context.GetPass()
		tierIs(t, resp.Context.Tier, 2, "silver")
		if resp.Context.PatreonUserId != "" || p.PaidTierId != nil || p.GetUnknown() {
			t.Fatalf("patreon_user_id = %q, pass = %v, want empty, no paid_tier_id, known", resp.Context.PatreonUserId, p)
		}
	})
	t.Run("empty address", func(t *testing.T) {
		p := fpGet(t, &models.Claims{TierID: 0, TierName: "free"}, nil, &pb.GetRequest{Email: ""}).Context.GetPass()
		if p.GetUnknown() {
			t.Fatalf("unknown with an empty address")
		}
		paidIs(t, p, 0)
	})
}

func TestGRPCGet_PassReadFails(t *testing.T) {
	st := testStore()
	st.fetch = bronzeFetch
	st.pass = func(_ context.Context, c *models.Claims, _, _ string) error {
		return applyPass(c, passRow{PassTierID: u32(9), PassExpiresAt: &fpExp, Live: true})
	}
	before, _ := ctxErrors(t)
	resp, err := (&GRPC{store: st}).Get(context.Background(), &pb.GetRequest{Email: "friend@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	tierIs(t, resp.Context.Tier, 1, "bronze")
	if resp.Context.GetPass() == nil || !resp.Context.GetPass().GetUnknown() {
		t.Fatalf("pass = %v, want unknown", resp.Context.GetPass())
	}
	if after, _ := ctxErrors(t); after-before != 1 {
		t.Fatalf("context pass delta = %v, want 1", after-before)
	}
}
