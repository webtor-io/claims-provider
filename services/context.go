package services

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/claims-provider/models"
)

var errNoTimeLeft = errors.New("no time left for claims context")

// contextFailed records a failed context read: the answer still goes out, so
// it is a counter and a log line, and a mark on the key's record (nil when
// there is none, as after a panic in the merge). A non-nil stack means a
// panic. The log carries no email or patreon id.
func (s *Store) contextFailed(c *models.Claims, src, part string, err error, stack []byte) {
	claimsContextErrorsTotal.WithLabelValues(part).Inc()
	e := log.WithError(err).WithFields(log.Fields{"source": src, "part": part})
	if stack != nil {
		e.WithField("stack", string(stack)).Error("claims context lookup failed")
	} else {
		e.Warn("claims context lookup failed")
	}
	if c == nil {
		return
	}
	switch part {
	case contextPartPass:
		c.PassFailed = true
	case contextPartPeriod:
		c.PeriodFailed = true
	}
}

// contextPart is one context read after the tier lookup. It fills its fields
// of c, or returns an error and leaves them nil.
type contextPart func(ctx context.Context, c *models.Claims, src, key string) error

// contextBudget is the most one key's context reads may take together.
const contextBudget = time.Second

// addContext never fails the record: an error, a timeout or a panic of a part
// leaves its fields nil and is counted. The budget leaves the other key's main
// lookup its full dbTimeout: the gRPC deadline of the caller (web-ui, 10 s) is
// shared by both keys. s.pass / s.period / s.trial nil means no reads (tests
// with a stubbed fetch).
func (s *Store) addContext(ctx context.Context, c *models.Claims, src, key string) {
	budget := contextBudget
	if dl, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(dl)-s.dbTimeout)
	}
	// Caller cancellation must not fail a part: the record is cached for every caller of the key.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(budget, 0))
	defer cancel()
	for _, p := range []struct {
		name string
		f    contextPart
	}{{contextPartPass, s.pass}, {contextPartPeriod, s.period}, {contextPartTrial, s.trial}} {
		if p.f == nil {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					s.contextFailed(c, src, p.name, fmt.Errorf("panic: %v", r), debug.Stack())
				}
			}()
			if budget <= 0 {
				s.contextFailed(c, src, p.name, errNoTimeLeft, nil)
				return
			}
			if err := p.f(ctx, c, src, key); err != nil {
				s.contextFailed(c, src, p.name, err, nil)
			}
		}()
	}
}
