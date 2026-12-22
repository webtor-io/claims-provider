package services

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
	"github.com/webtor-io/lazymap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Entries pushed out by capacity eviction must not leave anything behind.
// An expiry goroutine that outlives its evicted entry pins the entry and the
// request context its loader closed over; with more distinct keys per expiry
// window than the capacity, that grows without bound.
func TestStoreEvictionReleasesGoroutines(t *testing.T) {
	const (
		capacity = 10
		keys     = 1000
		expire   = 50 * time.Millisecond
	)
	st := &Store{LazyMap: lazymap.New[*models.Claims](&lazymap.Config{Concurrency: 1, Expire: expire, ErrorExpire: expire, Capacity: capacity})}
	st.fetch = func(ctx context.Context, email string) (*models.Claims, error) {
		return &models.Claims{TierID: 1}, nil
	}

	base := runtime.NumGoroutine()
	for i := 0; i < keys; i++ {
		if _, err := st.GetByEmail(context.Background(), fmt.Sprintf("u%d@example.com", i)); err != nil {
			t.Fatal(err)
		}
	}

	// Everything has expired or been evicted after one TTL; poll a while
	// longer so a slow (-race) run is not mistaken for a leak.
	var n int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if n = runtime.NumGoroutine(); n <= base+5 {
			return
		}
	}
	t.Fatalf("goroutines: %d before, %d after %d keys through a cache of %d", base, n, keys, capacity)
}

// A panic in a loader comes back from the cache as an error, not as a crash.
// Its message carries no site, so the log line must carry the stack.
func TestGRPCGet_LoaderPanicLogsStack(t *testing.T) {
	hook := new(logtest.Hook)
	old := log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	log.AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(old) })

	st := &Store{LazyMap: lazymap.New[*models.Claims](&lazymap.Config{Concurrency: 1, Expire: time.Minute, Capacity: 10})}
	st.fetch = func(ctx context.Context, email string) (*models.Claims, error) {
		panic("boom")
	}
	g := &GRPC{store: st}

	_, err := g.Get(context.Background(), &pb.GetRequest{Email: "a@example.com"})
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal", status.Code(err))
	}
	for _, e := range hook.AllEntries() {
		if e.Message != "failed to get claims by email" {
			continue
		}
		if s, _ := e.Data["stack"].(string); !strings.Contains(s, "TestGRPCGet_LoaderPanicLogsStack") {
			t.Fatalf("stack field does not point at the panic site: %q", s)
		}
		return
	}
	t.Fatal("no log line for the failed lookup")
}

// Forget drops the cached periods and trial reads of both keys, as it drops
// their claims.
func TestForgetDropsCachedContextReads(t *testing.T) {
	s := &Store{LazyMap: lazymap.New[*models.Claims](&lazymap.Config{Concurrency: 1, Expire: time.Minute, Capacity: 10}),
		periods: newPeriodCache(), trials: newTrialCache()}
	for _, k := range []string{lookupSourceEmail + ":a@example.test", lookupSourcePatreonID + ":p1"} {
		if _, err := s.periods.Get(k, func() (*periodEntry, error) { return &periodEntry{}, nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := s.trials.Get(k, func() (bool, error) { return true, nil }); err != nil {
			t.Fatal(err)
		}
	}
	s.Forget("a@example.test", "p1")
	if keys := s.periods.Keys(); len(keys) != 0 {
		t.Fatalf("cached periods after Forget: %v", keys)
	}
	if keys := s.trials.Keys(); len(keys) != 0 {
		t.Fatalf("cached trial reads after Forget: %v", keys)
	}
}
