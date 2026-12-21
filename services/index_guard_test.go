package services

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// countingCheck returns a check that answers st, err and counts its calls.
func countingCheck(calls *atomic.Int32, st indexState, err error) func(context.Context) (indexState, error) {
	return func(context.Context) (indexState, error) {
		calls.Add(1)
		return st, err
	}
}

// expire moves the guard's last check past the interval.
func expire(g *indexGuard) {
	g.checkedAt.Add(-int64(indexCheckInterval + time.Minute))
}

func periodErrors(t *testing.T) float64 {
	t.Helper()
	return counterValue(t, claimsContextErrorsTotal.WithLabelValues(contextPartPeriod))
}

func captureLog(t *testing.T) *logtest.Hook {
	t.Helper()
	hook := new(logtest.Hook)
	old := log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	log.AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(old) })
	return hook
}

func TestIndexGuard_FirstCheckThenCached(t *testing.T) {
	var g indexGuard
	var calls atomic.Int32
	check := countingCheck(&calls, indexState{userID: true, email: true}, nil)
	for i := 0; i < 2; i++ {
		st := g.get(context.Background(), check)
		if st == nil || !st.userID || !st.email {
			t.Fatalf("get %d = %v, want {true true}", i+1, st)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("checks = %d, want 1", n)
	}
}

func TestIndexGuard_RechecksAfterInterval(t *testing.T) {
	var g indexGuard
	var calls atomic.Int32
	g.get(context.Background(), countingCheck(&calls, indexState{userID: true, email: true}, nil))
	expire(&g)
	st := g.get(context.Background(), countingCheck(&calls, indexState{userID: true}, nil))
	if n := calls.Load(); n != 2 {
		t.Fatalf("checks = %d, want 2", n)
	}
	if st == nil || !st.userID || st.email {
		t.Fatalf("get = %v, want the new {true false}", st)
	}
}

// One builder checks; the others take the last result (none yet: nil) and
// do not wait for the check.
func TestIndexGuard_OneCheckerNoWaiting(t *testing.T) {
	var g indexGuard
	var calls atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	check := func(context.Context) (indexState, error) {
		calls.Add(1)
		<-release
		return indexState{userID: true, email: true}, nil
	}

	results := make(chan *indexState, 10)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- g.get(context.Background(), check)
		}()
	}
	timeout := time.After(5 * time.Second)
	for i := 0; i < 9; i++ {
		select {
		case st := <-results:
			if st != nil {
				t.Fatalf("a builder that did not check got %v, want nil", st)
			}
		case <-timeout:
			t.Fatalf("%d of 9 builders returned while the check ran: the others wait for it", i)
		}
	}
	unblock()
	wg.Wait()
	if st := <-results; st == nil || !st.userID || !st.email {
		t.Fatalf("checker got %v, want {true true}", st)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("checks = %d, want 1", n)
	}
}

func TestIndexGuard_ErrorKeepsPrevious(t *testing.T) {
	hook := captureLog(t)
	var g indexGuard
	var calls atomic.Int32
	g.get(context.Background(), countingCheck(&calls, indexState{userID: true, email: true}, nil))
	expire(&g)

	before := periodErrors(t)
	failing := countingCheck(&calls, indexState{}, errors.New("boom"))
	st := g.get(context.Background(), failing)
	if st == nil || !st.userID || !st.email {
		t.Fatalf("get after a failed check = %v, want the previous {true true}", st)
	}
	if d := periodErrors(t) - before; d != 1 {
		t.Fatalf("period errors delta = %v, want 1", d)
	}
	e := hook.LastEntry()
	if e == nil || e.Message != "claims context index check failed" || e.Level != log.WarnLevel || e.Data["part"] != contextPartPeriod {
		t.Fatalf("log entry = %+v", e)
	}

	st = g.get(context.Background(), failing)
	if n := calls.Load(); n != 2 {
		t.Fatalf("checks = %d, want 2: a failed check with a previous result waits the interval", n)
	}
	if st == nil || !st.userID || !st.email {
		t.Fatalf("next get = %v, want {true true}", st)
	}
}

func TestIndexGuard_ErrorWithoutResultRetries(t *testing.T) {
	captureLog(t)
	var g indexGuard
	var calls atomic.Int32
	before := periodErrors(t)
	if st := g.get(context.Background(), countingCheck(&calls, indexState{}, errors.New("boom"))); st != nil {
		t.Fatalf("get = %v, want nil", st)
	}
	if d := periodErrors(t) - before; d != 1 {
		t.Fatalf("period errors delta = %v, want 1", d)
	}
	st := g.get(context.Background(), countingCheck(&calls, indexState{userID: true, email: true}, nil))
	if n := calls.Load(); n != 2 {
		t.Fatalf("checks = %d, want 2: without a result the next builder checks again", n)
	}
	if st == nil || !st.userID || !st.email {
		t.Fatalf("get = %v, want {true true}", st)
	}
}

func TestIndexGuard_WarnsWhenEmailIndexOff(t *testing.T) {
	hook := captureLog(t)
	var g indexGuard
	var calls atomic.Int32
	check := countingCheck(&calls, indexState{userID: true}, nil)
	warns := func() (n int) {
		for _, e := range hook.AllEntries() {
			if e.Message == "payment-declined lookup by email off: index missing or invalid" && e.Level == log.WarnLevel {
				n++
			}
		}
		return n
	}
	g.get(context.Background(), check)
	g.get(context.Background(), check) // cached: no check, no warning
	if n := warns(); n != 1 {
		t.Fatalf("warnings after one check = %d, want 1", n)
	}
	expire(&g)
	g.get(context.Background(), check)
	if n := warns(); n != 2 {
		t.Fatalf("warnings after two checks = %d, want 2", n)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("checks = %d, want 2", n)
	}
}

// readIndexes reads the catalog: both indexes of the snapshot are valid, and
// a missing one reads as false, not as an error.
func TestReadIndexesPG(t *testing.T) {
	db := testPG(t)
	ctx := context.Background()
	st, err := readIndexes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if st != (indexState{userID: true, email: true}) {
		t.Fatalf("state = %+v, want both valid", st)
	}
	if _, err := db.Exec(`DROP INDEX patreon.message_member_email_lower_idx`); err != nil {
		t.Fatal(err)
	}
	st, err = readIndexes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if st != (indexState{userID: true}) {
		t.Fatalf("state without the email index = %+v, want {true false}", st)
	}
}
