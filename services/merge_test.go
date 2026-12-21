package services

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
)

// rec is a cache record of tier with the billing-period part as the store
// leaves it.
func rec(tier uint32, p *models.Period, d *models.Declined, failed bool) *models.Claims {
	return &models.Claims{TierID: tier, Period: p, Declined: d, PeriodFailed: failed}
}

// cloneRec copies a record down to the period and declined pointers, the
// parts mergeContext could write through.
func cloneRec(c *models.Claims) *models.Claims {
	if c == nil {
		return nil
	}
	n := *c
	if c.Period != nil {
		p := *c.Period
		if p.At != nil {
			at := *p.At
			p.At = &at
		}
		n.Period = &p
	}
	if c.Declined != nil {
		d := *c.Declined
		n.Declined = &d
	}
	return &n
}

// mergeChecked runs mergeContext and fails if it changed a record: the
// records belong to the cache.
func mergeChecked(t *testing.T, byPatreon, byEmail *models.Claims, asked bool, final uint32, won bool) (*pb.TierPeriod, *pb.PaymentDeclined) {
	t.Helper()
	p0, e0 := cloneRec(byPatreon), cloneRec(byEmail)
	tp, pd := mergeContext(byPatreon, byEmail, asked, final, won)
	if !reflect.DeepEqual(byPatreon, p0) || !reflect.DeepEqual(byEmail, e0) {
		t.Fatalf("mergeContext changed a record: patreon %+v -> %+v, email %+v -> %+v", p0, byPatreon, e0, byEmail)
	}
	return tp, pd
}

// periodIs checks the answer against the record period it must come from.
func periodIs(t *testing.T, tp *pb.TierPeriod, want *models.Period, member bool) {
	t.Helper()
	if want == nil {
		if tp != nil {
			t.Fatalf("tier_period = %v, want none", tp)
		}
		return
	}
	if tp == nil || tp.Source != want.Source || tp.State != want.State || tp.PatreonMember != member {
		t.Fatalf("tier_period = %v, want %+v with patreon_member %v", tp, want, member)
	}
	if want.At == nil {
		if tp.At != nil {
			t.Fatalf("at = %v, want none", tp.At)
		}
	} else if tp.At == nil || !tp.At.AsTime().Equal(*want.At) {
		t.Fatalf("at = %v, want %v", tp.At, want.At)
	}
}

func TestMergeContextPeriod(t *testing.T) {
	at := func(s string) *time.Time { v := utc(s); return &v }

	// Both records hold the answer's tier: the one holding it longest wins,
	// whichever key it came from. Best first.
	order := []*models.Period{
		{Source: "manual"},
		{Source: "patreon", State: "renewing", At: at("2027-01-12T00:00:00Z")},
		{Source: "patreon"},
		{Source: "manual", State: "fixed", At: at("2027-03-01T00:00:00Z")},
		{Source: "crypto", State: "prepaid", At: at("2027-02-20T00:00:00Z")},
		{Source: "patreon", State: "trial", At: at("2027-02-10T00:00:00Z")},
		{Source: "patreon", State: "cancelled", At: at("2027-02-01T00:00:00Z")},
	}
	for i := range order {
		for j := i + 1; j < len(order); j++ {
			a, b := order[i], order[j]
			tp, _ := mergeChecked(t, rec(2, a, nil, false), rec(2, b, nil, false), true, 2, false)
			periodIs(t, tp, a, false)
			tp, _ = mergeChecked(t, rec(2, b, nil, false), rec(2, a, nil, false), true, 2, false)
			periodIs(t, tp, a, false)
		}
	}

	// Same rank, same moment: the patreon: record wins, so the answer does
	// not depend on the order of rows or of the sorted records.
	x := &models.Period{Source: "crypto", State: "prepaid", At: at("2027-02-20T00:00:00Z")}
	y := &models.Period{Source: "manual", State: "fixed", At: at("2027-02-20T00:00:00Z")}
	tp, _ := mergeChecked(t, rec(2, x, nil, false), rec(2, y, nil, false), true, 2, false)
	periodIs(t, tp, x, false)
	tp, _ = mergeChecked(t, rec(2, y, nil, false), rec(2, x, nil, false), true, 2, false)
	periodIs(t, tp, y, false)

	renewing := &models.Period{Source: "patreon", State: "renewing", At: at("2027-01-12T00:00:00Z"), PatreonMember: true}
	prepaid := &models.Period{Source: "crypto", State: "prepaid", At: at("2027-02-20T00:00:00Z")}
	noDate := &models.Period{Source: "patreon", PatreonMember: true}
	for _, tc := range []struct {
		name               string
		byPatreon, byEmail *models.Claims
		asked              bool
		final              uint32
		won                bool
		want               *models.Period
		member             bool
	}{
		{"pass won", nil, rec(2, prepaid, nil, false), false, 2, true, nil, false},
		{"answer's tier only, member from any record", rec(1, renewing, nil, false), rec(2, prepaid, nil, false), true, 2, false, prepaid, true},
		{"patreon record failed", nil, rec(2, prepaid, nil, false), true, 2, false, nil, false},
		{"patreon record period failed", rec(2, nil, nil, true), rec(2, prepaid, nil, false), true, 2, false, nil, false},
		{"email record failed", rec(2, renewing, nil, false), nil, true, 2, false, nil, false},
		{"email record period failed", rec(2, renewing, nil, false), rec(2, nil, nil, true), true, 2, false, nil, false},
		{"patreon not asked", nil, rec(2, renewing, nil, false), false, 2, false, renewing, true},
		{"best has no source", nil, rec(2, &models.Period{PatreonMember: true}, nil, false), false, 2, false, nil, false},
		{"no honest date", nil, rec(2, noDate, nil, false), false, 2, false, noDate, true},
		{"no period read", nil, rec(2, nil, nil, false), false, 2, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp, pd := mergeChecked(t, tc.byPatreon, tc.byEmail, tc.asked, tc.final, tc.won)
			periodIs(t, tp, tc.want, tc.member)
			if pd != nil {
				t.Fatalf("payment_declined = %v on a paid answer", pd)
			}
		})
	}
}

func TestMergeContextDeclined(t *testing.T) {
	renewal := &models.Declined{Charge: "renewal", PatreonUserID: "777"}
	first := &models.Declined{Charge: "first", PatreonUserID: "888"}
	manual := &models.Period{Source: "manual"}
	for _, tc := range []struct {
		name               string
		byPatreon, byEmail *models.Claims
		asked              bool
		final              uint32
		want               *models.Declined
	}{
		{"paid answer", rec(0, nil, renewal, false), rec(2, manual, nil, false), true, 2, nil},
		{"patreon record, not email", rec(0, nil, renewal, false), rec(0, nil, first, false), true, 0, renewal},
		{"email ignored when patreon asked", rec(0, nil, nil, false), rec(0, nil, first, false), true, 0, nil},
		{"patreon record failed", nil, rec(0, nil, first, false), true, 0, nil},
		{"patreon record period failed", rec(0, nil, nil, true), rec(0, nil, first, false), true, 0, nil},
		{"email when patreon not asked", nil, rec(0, nil, first, false), false, 0, first},
		{"email record period failed", nil, rec(0, nil, first, true), false, 0, nil},
		{"email record failed", nil, nil, false, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp, pd := mergeChecked(t, tc.byPatreon, tc.byEmail, tc.asked, tc.final, false)
			if tc.want == nil {
				if pd != nil {
					t.Fatalf("payment_declined = %v, want none", pd)
				}
			} else if pd == nil || pd.Charge != tc.want.Charge || pd.PatreonUserId != tc.want.PatreonUserID {
				t.Fatalf("payment_declined = %v, want %+v", pd, tc.want)
			}
			if tc.final == 0 && tp != nil {
				t.Fatalf("tier_period = %v on a free answer", tp)
			}
		})
	}
}

// The declined payment comes from the patreon: record even when the email:
// record has its own, and Get leaves the cached records as they were
// (design §6.6, merge rule 6).
func TestGRPCGet_DeclinedFromPatreonRecord(t *testing.T) {
	st := testStore()
	st.fetchByPatreonID = func(context.Context, string) (*models.Claims, error) {
		return rec(0, nil, &models.Declined{Charge: "renewal", PatreonUserID: "777"}, false), nil
	}
	st.fetch = func(context.Context, string) (*models.Claims, error) {
		return rec(0, nil, &models.Declined{Charge: "first", PatreonUserID: "888"}, false), nil
	}
	ctx := context.Background()
	cached := func() (byPatreon, byEmail *models.Claims) {
		t.Helper()
		p, err := st.GetByPatreonID(ctx, "777")
		if err != nil {
			t.Fatal(err)
		}
		e, err := st.GetByEmail(ctx, "a@example.com")
		if err != nil {
			t.Fatal(err)
		}
		return p, e
	}
	p0, e0 := cached()
	p0, e0 = cloneRec(p0), cloneRec(e0)

	resp, err := (&GRPC{store: st}).Get(ctx, &pb.GetRequest{Email: "a@example.com", PatreonUserId: "777"})
	if err != nil {
		t.Fatal(err)
	}
	pd := resp.Context.GetPaymentDeclined()
	if pd.GetCharge() != "renewal" || pd.GetPatreonUserId() != "777" {
		t.Fatalf("payment_declined = %v, want renewal of 777", pd)
	}
	if resp.Context.TierPeriod != nil {
		t.Fatalf("tier_period = %v on a free answer", resp.Context.TierPeriod)
	}

	pd.Charge, pd.PatreonUserId = "changed", "changed" // the answer is the caller's, not the cache's
	if p1, e1 := cached(); !reflect.DeepEqual(p1, p0) || !reflect.DeepEqual(e1, e0) {
		t.Fatalf("cached records changed: patreon %+v -> %+v, email %+v -> %+v", p0, p1, e0, e1)
	}
}
