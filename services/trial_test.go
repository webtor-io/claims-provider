package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
)

// A paid key reads nothing: the store has no database, and the call still succeeds.
func TestReadTrial_PaidKeyReadsNothing(t *testing.T) {
	c := &models.Claims{TierID: 2}
	if err := (&Store{}).readTrial(context.Background(), c, lookupSourceEmail, "a@example.test"); err != nil || c.HadTrial {
		t.Fatalf("paid key: err %v had trial %v, want neither", err, c.HadTrial)
	}
	c = &models.Claims{}
	err := (&Store{}).readTrial(context.Background(), c, lookupSourceEmail, "a@example.test")
	if err == nil || !strings.Contains(err.Error(), "database is not initialized") {
		t.Fatalf("control: free key err = %v, want the missing database", err)
	}
}

// While another builder runs the first index check, the read is "no trial", not a failure.
func TestTrialFor_NoIndexStateYet(t *testing.T) {
	st := &Store{}
	st.idx.mu.Lock() // another builder is checking
	defer st.idx.mu.Unlock()
	for _, src := range []string{lookupSourceEmail, lookupSourcePatreonID} {
		c := &models.Claims{}
		if err := st.trialFor(context.Background(), nil, c, src, "x"); err != nil || c.HadTrial {
			t.Errorf("%s: err %v had trial %v, want neither", src, err, c.HadTrial)
		}
	}
}

// The unknown index state is not kept: the next read, once the check has a
// result, goes to the database.
func TestTrialFor_NoIndexStateIsNotCached(t *testing.T) {
	st := &Store{trials: newTrialCache()}
	st.idx.mu.Lock()
	defer st.idx.mu.Unlock()
	for _, src := range []string{lookupSourceEmail, lookupSourcePatreonID} {
		if err := st.trialFor(context.Background(), nil, &models.Claims{}, src, "x"); err != nil {
			t.Fatalf("%s: %v", src, err)
		}
	}
	if keys := st.trials.Keys(); len(keys) != 0 {
		t.Fatalf("cached trial reads without an index state: %v", keys)
	}
}

// The part runs in the builder, its result stays on the record, its failure is counted and keeps the record.
func TestAddContext_TrialPart(t *testing.T) {
	st := testStore()
	st.fetch = func(context.Context, string) (*models.Claims, error) { return &models.Claims{TierName: "free"}, nil }
	st.trial = func(_ context.Context, c *models.Claims, _, key string) error {
		if key == "fail@example.com" {
			return errors.New("boom")
		}
		c.HadTrial = true
		return nil
	}
	g := &GRPC{store: st}
	before := counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartTrial))
	for _, email := range []string{"a@example.com", "fail@example.com"} {
		resp, err := g.Get(context.Background(), &pb.GetRequest{Email: email})
		if err != nil || resp.GetContext().GetTier().GetName() != "free" {
			t.Fatalf("%s: tier %q err %v, want free", email, resp.GetContext().GetTier().GetName(), err)
		}
	}
	for email, want := range map[string]bool{"a@example.com": true, "fail@example.com": false} {
		c, err := st.GetByEmail(context.Background(), email)
		if err != nil || c.HadTrial != want {
			t.Errorf("%s: had trial %v err %v, want %v", email, c.HadTrial, err, want)
		}
	}
	if d := counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartTrial)) - before; d != 1 {
		t.Fatalf("claims_context_errors_total{part=trial} +%v, want +1", d)
	}
}

func TestHadTrial(t *testing.T) {
	yes, no := &models.Claims{HadTrial: true}, &models.Claims{}
	for _, c := range []struct {
		name               string
		final              uint32
		byPatreon, byEmail *models.Claims
		want               bool
	}{
		{"free, email record", 0, nil, yes, true},
		{"free, patreon record only", 0, yes, no, true},
		{"free, neither", 0, no, no, false},
		{"free, both lookups failed", 0, nil, nil, false},
		{"paid answer", 2, nil, yes, false},
	} {
		if got := hadTrial(c.final, c.byPatreon, c.byEmail); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestGRPCGet_HadTrial(t *testing.T) {
	tried := free
	tried.HadTrial = true
	triedPat := tried
	triedPat.PatreonUserID = "pat_1"
	paid := *silver
	paid.HadTrial = true
	plain := free
	emailOnly := &pb.GetRequest{Email: "a@example.test"}
	both := &pb.GetRequest{Email: "a@example.test", PatreonUserId: "pat_1"}
	for _, c := range []struct {
		name               string
		byEmail, byPatreon *models.Claims
		req                *pb.GetRequest
		want               bool
	}{
		{"free with a trial", &tried, nil, emailOnly, true},
		{"trial seen by patreon id only", &plain, &triedPat, both, true},
		{"email lookup failed", nil, &triedPat, both, true},
		{"paid tier", &paid, nil, emailOnly, false},
		{"pass wins", withPass(tried, silver), nil, emailOnly, false},
		{"free without a trial", &plain, nil, emailOnly, false},
	} {
		if got := fpGet(t, c.byEmail, c.byPatreon, c.req).Context.GetHadTrial(); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
