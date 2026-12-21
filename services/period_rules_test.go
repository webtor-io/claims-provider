package services

import (
	"reflect"
	"testing"
	"time"

	"github.com/webtor-io/claims-provider/models"
)

func ptr[T any](v T) *T { return &v }

var periodNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// patreonTime formats t the way Patreon sends its dates.
func patreonTime(t time.Time) string { return t.Format("2006-01-02T15:04:05.000-07:00") }

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// renewingMsg is an active monthly pledge; each case changes what it tests.
func renewingMsg(mod func(m *patreonMessage)) *patreonMessage {
	m := &patreonMessage{Event: "members:update", CreatedAt: utc("2026-12-15T00:00:00Z"), Attrs: patreonAttrs{
		PatronStatus: "active_patron", WillPayAmountCents: ptr[int64](500), PledgeCadence: ptr(1),
		NextChargeDate: "2027-01-12T00:00:00.000+00:00"}}
	if mod != nil {
		mod(m)
	}
	return m
}

// trialMsg is a trial as Patreon sends it: nothing to pay yet, no cadence, no charge date.
func trialMsg(prs string) *patreonMessage {
	return renewingMsg(func(m *patreonMessage) {
		m.Attrs.WillPayAmountCents, m.Attrs.PledgeCadence, m.Attrs.NextChargeDate = ptr[int64](0), nil, ""
		m.Attrs.PledgeRelationshipStart = prs
	})
}

func TestPatreonPeriod(t *testing.T) {
	cases := []struct {
		name      string
		m         *patreonMessage
		trial     bool
		trialDays int
		state     string
		at        string
	}{
		{name: "renewing month", m: renewingMsg(nil), state: "renewing", at: "2027-01-12T00:00:00Z"},
		{name: "renewing year", m: renewingMsg(func(m *patreonMessage) {
			m.Attrs.PledgeCadence, m.Attrs.NextChargeDate = ptr(12), "2027-09-01T00:00:00.000+00:00"
		}), state: "renewing", at: "2027-09-01T00:00:00Z"},
		{name: "will_pay 0", m: renewingMsg(func(m *patreonMessage) { m.Attrs.WillPayAmountCents = ptr[int64](0) }),
			state: "cancelled", at: "2027-01-12T00:00:00Z"},
		{name: "pledge delete", m: renewingMsg(func(m *patreonMessage) { m.Event = "members:pledge:delete" }),
			state: "cancelled", at: "2027-01-12T00:00:00Z"},
		{name: "window before ncd", m: renewingMsg(func(m *patreonMessage) {
			m.Event, m.CreatedAt = "members:pledge:delete", utc("2026-12-01T10:00:00Z")
			m.Attrs.PledgeCadence, m.Attrs.NextChargeDate = nil, "2027-12-01T00:00:00.000+00:00"
		}), state: "cancelled", at: "2027-01-06T10:00:00Z"},
		{name: "cancelled both past", m: renewingMsg(func(m *patreonMessage) {
			m.Event, m.CreatedAt = "members:pledge:delete", utc("2026-10-01T00:00:00Z")
			m.Attrs.NextChargeDate = "2026-11-01T00:00:00.000+00:00"
		})},
		{name: "trial 7", m: trialMsg("2026-12-16T07:00:00.000+00:00"), trial: true, trialDays: 7,
			state: "trial", at: "2026-12-23T07:00:00Z"},
		{name: "trial 0 days", m: trialMsg("2026-12-16T07:00:00.000+00:00"), trial: true},
		{name: "trial past", m: trialMsg("2026-12-01T07:00:00.000+00:00"), trial: true, trialDays: 7},
		{name: "trial ends now", m: trialMsg(patreonTime(periodNow.AddDate(0, 0, -7))), trial: true, trialDays: 7},
		{name: "trial without prs", m: trialMsg(""), trial: true, trialDays: 7},
		{name: "is_gifted", m: renewingMsg(func(m *patreonMessage) { m.Attrs.IsGifted = true })},
		{name: "not active_patron", m: renewingMsg(func(m *patreonMessage) { m.Attrs.PatronStatus = "declined_patron" })},
		{name: "m == nil"},
		{name: "ncd unparseable", m: renewingMsg(func(m *patreonMessage) { m.Attrs.NextChargeDate = "soon" })},
		{name: "ncd == now", m: renewingMsg(func(m *patreonMessage) { m.Attrs.NextChargeDate = patreonTime(periodNow) })},
		{name: "no will_pay", m: renewingMsg(func(m *patreonMessage) { m.Attrs.WillPayAmountCents = nil })},
		{name: "cancelled without ncd", m: renewingMsg(func(m *patreonMessage) {
			m.Attrs.WillPayAmountCents, m.Attrs.NextChargeDate = ptr[int64](0), ""
		})},
		{name: "ncd date only", m: renewingMsg(func(m *patreonMessage) { m.Attrs.NextChargeDate = "2027-01-12" }),
			state: "renewing", at: "2027-01-12T00:00:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := patreonPeriod(tc.m, tc.trial, tc.trialDays, periodNow)
			if p.Source != "patreon" || p.State != tc.state || (p.At == nil) != (p.State == "") {
				t.Fatalf("got %+v, want state %q", p, tc.state)
			}
			if tc.at != "" && !p.At.Equal(utc(tc.at)) {
				t.Fatalf("At = %v, want %s", p.At, tc.at)
			}
		})
	}
}

func TestPeriodCandidates(t *testing.T) {
	exp := utc("2027-07-20T18:42:00Z")
	rows := []periodRow{
		{Source: "patreon", TierID: 2, UserID: "uid1"},
		{Source: "patreon", TierID: 1, UserID: "uid2"},
		{Source: "patreon", TierID: 2, UserID: "uid3", Suppressed: true},
		{Source: "manual", TierID: 2},
		{Source: "crypto", TierID: 2, ExpireAt: &exp},
	}
	cands, member := periodCandidates(rows, 2)
	if want := []periodRow{rows[0], rows[3], rows[4]}; !reflect.DeepEqual(cands, want) || !member {
		t.Fatalf("got %+v member %v, want %+v member true", cands, member, want)
	}
	if cands, member := periodCandidates(rows[1:2], 2); len(cands) != 0 || !member {
		t.Fatalf("patreon of another tier: got %+v member %v", cands, member)
	}
	if cands, member := periodCandidates(rows[3:], 2); !reflect.DeepEqual(cands, rows[3:]) || member {
		t.Fatalf("no patreon rows: got %+v member %v", cands, member)
	}
}

func TestRowPeriod(t *testing.T) {
	exp := utc("2027-01-31T15:00:00Z")
	cases := []struct {
		r    periodRow
		want models.Period
	}{
		{periodRow{Source: "manual"}, models.Period{Source: "manual"}},
		{periodRow{Source: "manual", ExpireAt: &exp}, models.Period{Source: "manual", State: "fixed", At: &exp}},
		{periodRow{Source: "crypto", ExpireAt: &exp}, models.Period{Source: "crypto", State: "prepaid", At: &exp}},
	}
	for _, tc := range cases {
		if got := rowPeriod(tc.r); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("rowPeriod(%+v) = %+v, want %+v", tc.r, got, tc.want)
		}
	}
}

func TestBetterPeriod(t *testing.T) {
	at := func(s string) *time.Time { v := utc(s); return &v }
	// Best first: holds the tier longest.
	order := []*models.Period{
		{Source: "manual"},
		{Source: "patreon", State: "renewing", At: at("2027-02-12T00:00:00Z")},
		{Source: "patreon", State: "renewing", At: at("2027-01-12T00:00:00Z")},
		{Source: "patreon"},
		{Source: "manual", State: "fixed", At: at("2027-03-01T00:00:00Z")},
		{Source: "crypto", State: "prepaid", At: at("2027-02-20T00:00:00Z")},
		{Source: "patreon", State: "trial", At: at("2027-02-10T00:00:00Z")},
		{Source: "patreon", State: "cancelled", At: at("2027-02-01T00:00:00Z")},
		{},
		nil,
	}
	for i := range order {
		for j := i + 1; j < len(order); j++ {
			if order[j] == nil && order[i].Source == "" {
				continue // no candidate and no record are equally empty
			}
			if !betterPeriod(order[i], order[j]) || betterPeriod(order[j], order[i]) {
				t.Errorf("want %+v better than %+v", order[i], order[j])
			}
		}
		if p := order[i]; p != nil {
			if c := *p; betterPeriod(p, &c) {
				t.Errorf("%+v better than its equal: the first record must win a tie", p)
			}
		}
	}
}

func TestDeclinedOf(t *testing.T) {
	base := func(mod func(m *patreonMessage)) *patreonMessage {
		m := &patreonMessage{Event: "members:update", CreatedAt: periodNow.Add(-72 * time.Hour), Attrs: patreonAttrs{
			Email: "a@b.c", PatronStatus: "declined_patron", WillPayAmountCents: ptr[int64](500),
			LastChargeStatus: "Declined", LastChargeDate: patreonTime(periodNow.Add(-72 * time.Hour)),
			CampaignLifetimeSupportCents: 1200}}
		if mod != nil {
			mod(m)
		}
		return m
	}
	renewal := &models.Declined{Charge: "renewal", PatreonUserID: "777"}
	cases := []struct {
		name       string
		m          *patreonMessage
		key        string
		viaEmail   bool
		suppressed bool
		want       *models.Declined
	}{
		{name: "base", m: base(nil), want: renewal},
		{name: "fraud", m: base(func(m *patreonMessage) { m.Attrs.LastChargeStatus = "Fraud" }), want: renewal},
		{name: "no charge status", m: base(func(m *patreonMessage) { m.Attrs.LastChargeStatus = "" })},
		{name: "members:delete", m: base(func(m *patreonMessage) { m.Event = "members:delete" })},
		{name: "members:pledge:delete", m: base(func(m *patreonMessage) { m.Event = "members:pledge:delete" })},
		{name: "pay 0", m: base(func(m *patreonMessage) { m.Attrs.WillPayAmountCents = ptr[int64](0) })},
		{name: "no will_pay", m: base(func(m *patreonMessage) { m.Attrs.WillPayAmountCents = nil })},
		{name: "lcd 31 days", m: base(func(m *patreonMessage) {
			m.Attrs.LastChargeDate = patreonTime(periodNow.Add(-31 * 24 * time.Hour))
		}), want: renewal},
		{name: "lcd 32 days", m: base(func(m *patreonMessage) {
			m.Attrs.LastChargeDate = patreonTime(periodNow.Add(-32 * 24 * time.Hour))
		})},
		{name: "lcd missing", m: base(func(m *patreonMessage) { m.Attrs.LastChargeDate = "" })},
		{name: "former_patron", m: base(func(m *patreonMessage) { m.Attrs.PatronStatus = "former_patron" })},
		{name: "active_patron", m: base(func(m *patreonMessage) { m.Attrs.PatronStatus = "active_patron" })},
		{name: "by email, same address", m: base(nil), key: "A@B.c", viaEmail: true, want: renewal},
		{name: "by email, other address", m: base(nil), key: "x@y.z", viaEmail: true},
		{name: "suppressed", m: base(nil), suppressed: true},
		{name: "first charge", m: base(func(m *patreonMessage) { m.Attrs.CampaignLifetimeSupportCents = 0 }),
			want: &models.Declined{Charge: "first", PatreonUserID: "777"}},
		{name: "m == nil"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := declinedOf(tc.m, "777", tc.key, tc.viaEmail, tc.suppressed, periodNow)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
