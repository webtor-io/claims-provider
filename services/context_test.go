package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
	"github.com/webtor-io/lazymap"
)

func testStore() *Store {
	return &Store{LazyMap: lazymap.New[*models.Claims](&lazymap.Config{Concurrency: 1, Expire: time.Minute, Capacity: 10})}
}

func bronzeFetch(context.Context, string) (*models.Claims, error) {
	return &models.Claims{TierID: 1, TierName: "bronze"}, nil
}

// Must stay the first test of the package's first test file: once any test has
// counted a failure, both series exist anyway.
func TestContextErrorSeriesExistAtStart(t *testing.T) {
	if n := testutil.CollectAndCount(claimsContextErrorsTotal); n != 2 {
		t.Fatalf("claims_context_errors_total series = %d, want 2 (pass, period) before any failure", n)
	}
}

func TestGRPCGet_MergeSeesRecordsByKey(t *testing.T) {
	st := testStore()
	st.fetch = bronzeFetch
	st.fetchByPatreonID = func(context.Context, string) (*models.Claims, error) { return nil, errors.New("boom") }
	type call struct {
		byPatreon, byEmail *models.Claims
		asked              bool
		final              uint32
		won                bool
	}
	var got []call
	g := &GRPC{store: st, merge: func(p, e *models.Claims, asked bool, final uint32, won bool) (*pb.TierPeriod, *pb.PaymentDeclined) {
		got = append(got, call{p, e, asked, final, won})
		return &pb.TierPeriod{Source: "manual"}, nil
	}}
	resp, err := g.Get(context.Background(), &pb.GetRequest{Email: "a@example.com", PatreonUserId: "777"})
	if err != nil {
		t.Fatal(err)
	}
	if s := resp.Context.GetTierPeriod().GetSource(); s != "manual" {
		t.Fatalf("tier_period.source = %q, want manual", s)
	}
	if len(got) != 1 || got[0].byPatreon != nil || got[0].byEmail == nil || got[0].byEmail.TierName != "bronze" ||
		!got[0].asked || got[0].final != 1 || got[0].won {
		t.Fatalf("merge call 0 = %+v", got)
	}
	if _, err = g.Get(context.Background(), &pb.GetRequest{Email: "b@example.com"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].byPatreon != nil || got[1].asked {
		t.Fatalf("merge call 1 = %+v", got)
	}
}

func TestGRPCGet_MergePanicIsRecovered(t *testing.T) {
	hook := new(logtest.Hook)
	old := log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	log.AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(old) })

	st := testStore()
	st.fetch = bronzeFetch
	g := &GRPC{store: st, merge: func(*models.Claims, *models.Claims, bool, uint32, bool) (*pb.TierPeriod, *pb.PaymentDeclined) {
		panic("boom")
	}}
	before := counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartPeriod))
	resp, err := g.Get(context.Background(), &pb.GetRequest{Email: "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Context.Tier.Name != "bronze" || resp.Context.TierPeriod != nil || resp.Context.PaymentDeclined != nil {
		t.Fatalf("context = %v", resp.Context)
	}
	if d := counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartPeriod)) - before; d != 1 {
		t.Fatalf("period errors delta = %v, want 1", d)
	}
	found := false
	for _, e := range hook.AllEntries() {
		for _, v := range e.Data {
			if s, ok := v.(string); ok && strings.Contains(s, "a@example.com") {
				t.Fatalf("log entry carries the email: %v", e.Data)
			}
		}
		if strings.Contains(e.Message, "a@example.com") {
			t.Fatalf("log message carries the email: %q", e.Message)
		}
		if e.Message != "claims context lookup failed" {
			continue
		}
		found = true
		stack, _ := e.Data["stack"].(string)
		if e.Level != log.ErrorLevel || e.Data["part"] != contextPartPeriod || !strings.Contains(stack, "TestGRPCGet_MergePanicIsRecovered") {
			t.Fatalf("entry = level %v data %v", e.Level, e.Data)
		}
	}
	if !found {
		t.Fatal("no \"claims context lookup failed\" entry")
	}
}
