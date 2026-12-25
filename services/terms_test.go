package services

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
	"google.golang.org/protobuf/proto"
)

// termsStore answers a@, b@, c@example.test with the free tier, and reads
// terms through read.
func termsStore(read func(ctx context.Context, tierID uint32) ([]models.TierTrial, error)) *Store {
	st := testStore()
	st.fetch = func(context.Context, string) (*models.Claims, error) {
		c := free
		c.DownloadRate = u64(5)
		return &c, nil
	}
	st.terms, st.termsCache = read, newTermsCache(time.Minute)
	return st
}

func termsGet(t *testing.T, st *Store, ctx context.Context, req *pb.GetRequest) *pb.GetResponse {
	t.Helper()
	resp, err := (&GRPC{store: st}).Get(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func trialsAre(t *testing.T, resp *pb.GetResponse, want ...*pb.Trial) {
	t.Helper()
	got := resp.GetClaims().GetTrials()
	if !slices.EqualFunc(got, want, func(a, b *pb.Trial) bool { return proto.Equal(a, b) }) {
		t.Fatalf("trials = %v, want %v", got, want)
	}
}

const (
	vault = pb.TrialKind_TRIAL_KIND_VAULT
	film  = pb.TrialKind_TRIAL_KIND_FILM
)

var vaultTerms = []models.TierTrial{{Kind: int16(vault), Resources: 2, Days: 4, MaxGB: u32(7)}}

func TestTerms_OfTheAnswersTier(t *testing.T) {
	rows := map[uint32][]models.TierTrial{
		0: {{Kind: int16(film), Resources: 1, Days: 6, Rate: u64(9)}, vaultTerms[0]},
		2: {{Kind: int16(film), Resources: 3, Days: 5}},
	}
	freeTrials := []*pb.Trial{
		{Kind: film, Resources: 1, Days: 6, Rate: u64(9)},
		{Kind: vault, Resources: 2, Days: 4, MaxGb: u32(7)},
	}
	for _, c := range []struct {
		name               string
		byEmail, byPatreon *models.Claims
		asked              uint32
		want               []*pb.Trial
	}{
		{"free by email", &free, nil, 0, freeTrials},
		{"free by patreon, silver by email", silver, &free, 2, []*pb.Trial{{Kind: film, Resources: 3, Days: 5}}},
		{"free with a gold pass", withPass(free, gold), nil, 3, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked []uint32
			st := termsStore(func(_ context.Context, tierID uint32) ([]models.TierTrial, error) {
				asked = append(asked, tierID)
				return rows[tierID], nil
			})
			st.fetch = func(context.Context, string) (*models.Claims, error) { return c.byEmail, nil }
			st.fetchByPatreonID = func(context.Context, string) (*models.Claims, error) { return c.byPatreon, nil }
			req := &pb.GetRequest{Email: "a@example.test"}
			if c.byPatreon != nil {
				req.PatreonUserId = "pat_1"
			}
			trialsAre(t, termsGet(t, st, context.Background(), req), c.want...)
			if !slices.Equal(asked, []uint32{c.asked}) {
				t.Fatalf("asked for the terms of tiers %v, want only %d", asked, c.asked)
			}
		})
	}
}

// The terms belong to the tier: other people of it, and a fresh answer about
// one of them, read nothing again.
func TestTerms_AreReadOncePerTier(t *testing.T) {
	var asked []uint32
	st := termsStore(func(_ context.Context, tierID uint32) ([]models.TierTrial, error) {
		asked = append(asked, tierID)
		if tierID == 0 {
			return vaultTerms, nil
		}
		return nil, nil
	})
	want := &pb.Trial{Kind: vault, Resources: 2, Days: 4, MaxGb: u32(7)}
	for _, req := range []*pb.GetRequest{
		{Email: "a@example.test"}, {Email: "b@example.test"}, {Email: "c@example.test"}, {Email: "a@example.test", Fresh: true},
	} {
		trialsAre(t, termsGet(t, st, context.Background(), req), want)
	}
	st.fetch = func(context.Context, string) (*models.Claims, error) { return silver, nil }
	trialsAre(t, termsGet(t, st, context.Background(), &pb.GetRequest{Email: "paid@example.test"}))
	if !slices.Equal(asked, []uint32{0, 2}) {
		t.Fatalf("terms read for tiers %v, want 0 and 2 once each", asked)
	}
}

func TestTerms_FailureKeepsTheAnswer(t *testing.T) {
	termsErrors := claimsContextErrorsTotal.WithLabelValues(contextPartTerms)
	lookupErrors := claimsLookupsTotal.WithLabelValues(lookupSourceEmail, outcomeError)
	req := &pb.GetRequest{Email: "a@example.test"}

	for name, read := range map[string]func(context.Context, uint32) ([]models.TierTrial, error){
		"error": func(context.Context, uint32) ([]models.TierTrial, error) { return nil, errors.New("boom") },
		"panic": func(context.Context, uint32) ([]models.TierTrial, error) { panic("boom") },
	} {
		t.Run(name, func(t *testing.T) {
			st := termsStore(read)
			c0, l0 := counterValue(t, termsErrors), counterValue(t, lookupErrors)
			for i := 0; i < 5; i++ {
				resp := termsGet(t, st, context.Background(), req)
				tierIs(t, resp.Context.Tier, 0, "free")
				if r := resp.Claims.Connection.GetRate(); r != 5 {
					t.Fatalf("rate = %d, want 5", r)
				}
				trialsAre(t, resp)
			}
			if d := counterValue(t, termsErrors) - c0; d != 1 {
				t.Errorf("claims_context_errors_total{part=terms} +%v, want +1", d)
			}
			if d := counterValue(t, lookupErrors) - l0; d != 0 {
				t.Errorf("claims_lookups_total{outcome=error} +%v, want +0", d)
			}
		})
	}

	// The result is everyone's: a caller out of time or gone must not leave
	// the others of its tier without terms.
	want := &pb.Trial{Kind: vault, Resources: 2, Days: 4, MaxGb: u32(7)}
	read := func(ctx context.Context, _ uint32) ([]models.TierTrial, error) {
		dl, ok := ctx.Deadline()
		if left := time.Until(dl); !ok || left > contextBudget || left < contextBudget/2 {
			t.Errorf("read has %v (deadline %v), want its own %v", left, ok, contextBudget)
		}
		return vaultTerms, ctx.Err()
	}
	t.Run("caller out of time", func(t *testing.T) {
		st := termsStore(read)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		c0 := counterValue(t, termsErrors)
		trialsAre(t, termsGet(t, st, ctx, req))
		if d := counterValue(t, termsErrors) - c0; d != 1 {
			t.Errorf("claims_context_errors_total{part=terms} +%v, want +1", d)
		}
		trialsAre(t, termsGet(t, st, context.Background(), req), want)
	})
	t.Run("caller gone", func(t *testing.T) {
		st := termsStore(read)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		trialsAre(t, termsGet(t, st, ctx, req), want)
	})
}

// A failure is kept for 10 seconds, terms as long as the claims are.
func TestTerms_AreReadAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		st := termsStore(func(context.Context, uint32) ([]models.TierTrial, error) {
			if reads++; reads == 1 {
				return nil, errors.New("boom")
			}
			return vaultTerms, nil
		})
		for _, step := range []struct {
			after       time.Duration
			reads, rows int
		}{{0, 1, 0}, {9 * time.Second, 1, 0}, {2 * time.Second, 2, 1}, {59 * time.Second, 2, 1}, {2 * time.Second, 3, 1}} {
			time.Sleep(step.after)
			if got := st.Terms(context.Background(), 0); len(got) != step.rows || reads != step.reads {
				t.Fatalf("after %v more: %d rows, %d reads, want %d and %d", step.after, len(got), reads, step.rows, step.reads)
			}
		}
	})
}

func TestReadTermsPG(t *testing.T) {
	db := testPG(t)
	pgExec(t, db, `INSERT INTO public.tier_trial (tier_id, kind, enabled, resources, days, max_gb, rate) VALUES
		(0, 1, true, 2, 4, 7, NULL), (0, 2, false, 1, 6, NULL, 9), (2, 2, true, 3, 5, NULL, 9)`)
	got, err := queryTerms(context.Background(), db, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != int16(vault) || got[0].Resources != 2 || got[0].Days != 4 || got[0].MaxGB == nil || *got[0].MaxGB != 7 || got[0].Rate != nil {
		t.Fatalf("terms of tier 0 = %+v, want its enabled vault row only", got)
	}
	got, err = queryTerms(context.Background(), db, 2)
	if err != nil || len(got) != 1 || got[0].MaxGB != nil || got[0].Rate == nil || *got[0].Rate != 9 {
		t.Fatalf("terms of tier 2 = %+v err %v, want film at 9 with no size", got, err)
	}
	pgExec(t, db, `DROP TABLE public.tier_trial`)
	if got, err = queryTerms(context.Background(), db, 0); err == nil {
		t.Fatalf("terms without the table = %+v, want an error", got)
	}
}
