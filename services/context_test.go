package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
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
// counted a failure, every series exists anyway.
func TestContextErrorSeriesExistAtStart(t *testing.T) {
	if n := testutil.CollectAndCount(claimsContextErrorsTotal); n != 4 {
		t.Fatalf("claims_context_errors_total series = %d, want 4 (pass, period, trial, terms) before any failure", n)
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

// lookupSecondsSum reads the sample sum of claims_lookup_seconds{source}
// off the default registry.
func lookupSecondsSum(t *testing.T, source string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "claims_lookup_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "source" && lp.GetValue() == source {
					return m.GetHistogram().GetSampleSum()
				}
			}
		}
	}
	return 0
}

func ctxErrors(t *testing.T) (pass, period float64) {
	return counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartPass)),
		counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartPeriod))
}

func nopPart(context.Context, *models.Claims, string, string) error { return nil }

func TestAddContext_NoHooksNoReads(t *testing.T) {
	st := testStore()
	st.fetch = bronzeFetch
	g := &GRPC{store: st}
	p0, r0 := ctxErrors(t)
	if _, err := g.Get(context.Background(), &pb.GetRequest{Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	// Budget exhausted, but a nil part is skipped before the budget check.
	st.dbTimeout = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := g.Get(ctx, &pb.GetRequest{Email: "b@example.com"}); err != nil {
		t.Fatal(err)
	}
	if p, r := ctxErrors(t); p != p0 || r != r0 {
		t.Fatalf("context errors moved: pass %v->%v period %v->%v", p0, p, r0, r)
	}
}

func TestAddContext_RunsInTheBuilder(t *testing.T) {
	var calls []string
	st := testStore()
	st.fetch, st.fetchByPatreonID = bronzeFetch, bronzeFetch
	st.pass = func(_ context.Context, _ *models.Claims, src, key string) error {
		calls = append(calls, src+" pass "+key)
		return nil
	}
	st.period = func(_ context.Context, _ *models.Claims, src, key string) error {
		calls = append(calls, src+" period "+key)
		return nil
	}
	g := &GRPC{store: st}
	req := &pb.GetRequest{Email: "a@example.com", PatreonUserId: "777"}
	get := func(r *pb.GetRequest) {
		t.Helper()
		if _, err := g.Get(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	get(req)
	want := []string{"patreon_id pass 777", "patreon_id period 777", "email pass a@example.com", "email period a@example.com"}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	get(req)
	if len(calls) != 4 {
		t.Fatalf("cached record re-read: %d calls", len(calls))
	}
	get(&pb.GetRequest{Email: "a@example.com", PatreonUserId: "777", Fresh: true})
	if len(calls) != 8 {
		t.Fatalf("fresh: %d calls, want 8", len(calls))
	}
	get(&pb.GetRequest{Email: ""})
	if len(calls) != 8 {
		t.Fatalf("empty address read context: %d calls", len(calls))
	}
}

func TestAddContext_FailureKeepsTheRecord(t *testing.T) {
	reads := 0
	st := testStore()
	st.fetch = func(context.Context, string) (*models.Claims, error) {
		reads++
		return &models.Claims{TierID: 1, TierName: "bronze"}, nil
	}
	st.pass = func(context.Context, *models.Claims, string, string) error {
		time.Sleep(100 * time.Millisecond)
		return errors.New("boom")
	}
	st.period = func(context.Context, *models.Claims, string, string) error { return context.DeadlineExceeded }
	g := &GRPC{store: st}
	lk := func(outcome string) float64 {
		return counterValue(t, claimsLookupsTotal.WithLabelValues(lookupSourceEmail, outcome))
	}
	e0, ok0 := lk(outcomeError), lk(outcomeOK)
	p0, r0 := ctxErrors(t)
	s0 := lookupSecondsSum(t, lookupSourceEmail)
	for i := 0; i < 2; i++ {
		resp, err := g.Get(context.Background(), &pb.GetRequest{Email: "a@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Context.Tier.Name != "bronze" {
			t.Fatalf("tier = %q", resp.Context.Tier.Name)
		}
	}
	if reads != 1 {
		t.Fatalf("reads = %d, want 1", reads)
	}
	c, _ := st.GetByEmail(context.Background(), "a@example.com")
	if !c.PassFailed || !c.PeriodFailed {
		t.Fatalf("flags = pass %v period %v", c.PassFailed, c.PeriodFailed)
	}
	p, r := ctxErrors(t)
	if d := lk(outcomeError) - e0; d != 0 {
		t.Fatalf("lookups error delta = %v", d)
	}
	if d := lk(outcomeOK) - ok0; d != 1 {
		t.Fatalf("lookups ok delta = %v", d)
	}
	if p-p0 != 1 || r-r0 != 1 {
		t.Fatalf("context deltas pass %v period %v, want 1 1", p-p0, r-r0)
	}
	if d := lookupSecondsSum(t, lookupSourceEmail) - s0; d >= 0.05 {
		t.Fatalf("lookup seconds delta = %v: the hook is inside instrumentLookup", d)
	}
}

func TestAddContext_PanicIsRecovered(t *testing.T) {
	hook := new(logtest.Hook)
	old := log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	log.AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(old) })

	for _, part := range []string{contextPartPass, contextPartPeriod} {
		t.Run(part, func(t *testing.T) {
			hook.Reset()
			reads := 0
			st := testStore()
			st.fetch = func(context.Context, string) (*models.Claims, error) {
				reads++
				return &models.Claims{TierID: 1, TierName: "bronze"}, nil
			}
			other := false
			boom := func(context.Context, *models.Claims, string, string) error { panic("boom") }
			ran := func(context.Context, *models.Claims, string, string) error { other = true; return nil }
			if part == contextPartPass {
				st.pass, st.period = boom, ran
			} else {
				st.pass, st.period = ran, boom
			}
			g := &GRPC{store: st}
			e0 := counterValue(t, claimsLookupsTotal.WithLabelValues(lookupSourceEmail, outcomeError))
			c0 := counterValue(t, claimsContextErrorsTotal.WithLabelValues(part))
			for i := 0; i < 2; i++ {
				resp, err := g.Get(context.Background(), &pb.GetRequest{Email: "a@example.com"})
				if err != nil {
					t.Fatal(err)
				}
				if resp.Context.Tier.Name != "bronze" {
					t.Fatalf("tier = %q", resp.Context.Tier.Name)
				}
			}
			if !other || reads != 1 {
				t.Fatalf("other part ran = %v, reads = %d", other, reads)
			}
			if d := counterValue(t, claimsContextErrorsTotal.WithLabelValues(part)) - c0; d != 1 {
				t.Fatalf("context %s delta = %v", part, d)
			}
			if d := counterValue(t, claimsLookupsTotal.WithLabelValues(lookupSourceEmail, outcomeError)) - e0; d != 0 {
				t.Fatalf("lookups error delta = %v", d)
			}
			c, _ := st.GetByEmail(context.Background(), "a@example.com")
			if c.PassFailed != (part == contextPartPass) || c.PeriodFailed != (part == contextPartPeriod) {
				t.Fatalf("flags = pass %v period %v", c.PassFailed, c.PeriodFailed)
			}
			found := false
			for _, e := range hook.AllEntries() {
				if e.Message != "claims context lookup failed" {
					continue
				}
				found = true
				stack, _ := e.Data["stack"].(string)
				if e.Level != log.ErrorLevel || e.Data["part"] != part || !strings.Contains(stack, "TestAddContext_PanicIsRecovered") {
					t.Fatalf("entry = level %v data %v", e.Level, e.Data)
				}
			}
			if !found {
				t.Fatal("no \"claims context lookup failed\" entry")
			}
		})
	}
}

func TestAddContext_Budget(t *testing.T) {
	var gotPass, gotPeriod time.Duration
	var calls int
	rec := func(dst *time.Duration) contextPart {
		return func(ctx context.Context, _ *models.Claims, _, _ string) error {
			calls++
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("hook ctx has no deadline")
			}
			*dst = time.Until(dl)
			return nil
		}
	}
	newStore := func(dbTimeout time.Duration) *Store {
		st := testStore()
		st.fetch = bronzeFetch
		st.dbTimeout = dbTimeout
		st.pass, st.period = rec(&gotPass), rec(&gotPeriod)
		calls = 0
		return st
	}
	get := func(st *Store, ctx context.Context, email string) {
		t.Helper()
		if _, err := (&GRPC{store: st}).Get(ctx, &pb.GetRequest{Email: email}); err != nil {
			t.Fatal(err)
		}
	}
	inRange := func(name string, got, lo, hi time.Duration) {
		t.Helper()
		if got <= lo || got > hi {
			t.Fatalf("%s: got %v, want in (%v, %v]", name, got, lo, hi)
		}
	}

	st := newStore(5 * time.Second)
	get(st, context.Background(), "a@example.com")
	if calls != 2 {
		t.Fatalf("a: calls = %d", calls)
	}
	inRange("a pass", gotPass, 900*time.Millisecond, time.Second)
	inRange("a period", gotPeriod, 900*time.Millisecond, time.Second)

	st = newStore(10 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second+300*time.Millisecond)
	defer cancel()
	get(st, ctx, "b@example.com")
	if calls != 2 {
		t.Fatalf("b: calls = %d", calls)
	}
	inRange("b pass", gotPass, 0, 300*time.Millisecond)
	inRange("b period", gotPeriod, 0, 300*time.Millisecond)

	st = newStore(time.Hour)
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Minute)
	defer cancel2()
	p0, r0 := ctxErrors(t)
	get(st, ctx2, "c@example.com")
	if calls != 0 {
		t.Fatalf("c: hooks called %d times", calls)
	}
	p, r := ctxErrors(t)
	if p-p0 != 1 || r-r0 != 1 {
		t.Fatalf("c: deltas pass %v period %v", p-p0, r-r0)
	}
	c, _ := st.GetByEmail(context.Background(), "c@example.com")
	if !c.PassFailed || !c.PeriodFailed {
		t.Fatalf("c: flags = pass %v period %v", c.PassFailed, c.PeriodFailed)
	}
}

func TestAddContext_CallerCancelDoesNotFailPart(t *testing.T) {
	st := testStore()
	st.fetch = bronzeFetch
	var partErr error
	ctx, cancel := context.WithCancel(context.Background())
	st.pass = func(pctx context.Context, _ *models.Claims, _, _ string) error {
		cancel()
		partErr = pctx.Err()
		return partErr
	}
	c := &models.Claims{}
	st.addContext(ctx, c, "email", "a@example.com")
	if partErr != nil || c.PassFailed {
		t.Fatalf("part ctx err = %v, PassFailed = %v, want nil, false", partErr, c.PassFailed)
	}
}
