package services

import (
	"errors"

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
