package services

import (
	"context"
	"fmt"
	"net"
	"runtime/debug"
	"sort"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/claims-provider/models"
	pb "github.com/webtor-io/claims-provider/proto"
	"github.com/webtor-io/lazymap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	grpcHostFlag = "grpc-host"
	grpcPortFlag = "grpc-port"
)

func RegisterGRPCFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   grpcHostFlag,
			Usage:  "grpc listening host",
			Value:  "",
			EnvVar: "GRPC_HOST",
		},
		cli.IntFlag{
			Name:   grpcPortFlag,
			Usage:  "grpc listening port",
			Value:  50051,
			EnvVar: "GRPC_PORT",
		},
	)
}

type GRPC struct {
	pb.UnimplementedClaimsProviderServer
	host  string
	port  int
	ln    net.Listener
	srv   *grpc.Server
	store *Store
	// merge replaces mergeContext in tests; nil means mergeContext.
	merge func(byPatreon, byEmail *models.Claims, patreonAsked bool, final uint32, passWon bool) (*pb.TierPeriod, *pb.PaymentDeclined)
}

// mergeContext builds the billing-period and payment-declined parts of the
// answer from the records by key (nil: not asked or failed). final is the
// answer's tier. A record whose period part failed counts as unknown, never as
// "nothing to show", and is not replaced by the other key. The records belong
// to the cache: the answer is built from new objects, nothing is written back.
func mergeContext(byPatreon, byEmail *models.Claims, patreonAsked bool, final uint32, passWon bool) (*pb.TierPeriod, *pb.PaymentDeclined) {
	failed := func(r *models.Claims) bool { return r == nil || r.PeriodFailed }

	var tp *pb.TierPeriod
	// Without every asked record the patreon_member OR is incomplete: it could
	// hide the Patreon block of someone who pays Patreon on the other key.
	if !passWon && !failed(byEmail) && !(patreonAsked && failed(byPatreon)) {
		var best *models.Period
		member := false
		// Fixed order, not the sorted records: on a tie the patreon: record wins.
		// A period without a source ranks as none, so it never becomes best.
		for _, r := range []*models.Claims{byPatreon, byEmail} {
			if r == nil || r.Period == nil {
				continue
			}
			member = member || r.Period.PatreonMember
			if r.TierID == final && betterPeriod(r.Period, best) {
				best = r.Period
			}
		}
		if best != nil {
			tp = &pb.TierPeriod{Source: best.Source, State: best.State, PatreonMember: member}
			if best.At != nil {
				tp.At = timestamppb.New(*best.At)
			}
		}
	}

	var pd *pb.PaymentDeclined
	if final == 0 {
		// The patron asked by id: only the patreon: record speaks for the payment.
		r := byEmail
		if patreonAsked {
			r = byPatreon
		}
		if !failed(r) && r.Declined != nil {
			pd = &pb.PaymentDeclined{Charge: r.Declined.Charge, PatreonUserId: r.Declined.PatreonUserID}
		}
	}
	return tp, pd
}

// mergeSafe runs the merge under recover: the server has no recovery
// interceptor, so a panic here would take the process down.
func (s *GRPC) mergeSafe(byPatreon, byEmail *models.Claims, patreonAsked bool, final uint32, passWon bool) (tp *pb.TierPeriod, pd *pb.PaymentDeclined) {
	defer func() {
		if r := recover(); r != nil {
			s.store.contextFailed(nil, "merge", contextPartPeriod, fmt.Errorf("panic: %v", r), debug.Stack())
			tp, pd = nil, nil
		}
	}()
	merge := s.merge
	if merge == nil {
		merge = mergeContext
	}
	return merge(byPatreon, byEmail, patreonAsked, final, passWon)
}

// NewGRPC returns a new GRPC server
func NewGRPC(c *cli.Context, s *Store) *GRPC {
	// Build and return a new GRPC server
	return &GRPC{
		// Host and port to listen on
		host: c.String(grpcHostFlag),
		port: c.Int(grpcPortFlag),
		// Store to get claims from
		store: s,
	}
}

// Serve starts the gRPC server
func (s *GRPC) Serve() error {
	// Build address
	addr := fmt.Sprintf("%s:%d", s.host, s.port)

	// Listen to TCP connection
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.Wrap(err, "failed to listen to tcp connection")
	}

	// Save the listener
	s.ln = listener

	gs := s.newServer()
	// store server pointer for graceful shutdown
	s.srv = gs

	// Log the start message
	log.Infof("serving GRPC at %v", addr)

	// Start the server
	return gs.Serve(listener)
}

// newServer builds the gRPC server with its interceptors and the service
// registered. Split from Serve so a test can drive the same server over an
// in-memory listener.
func (s *GRPC) newServer() *grpc.Server {
	// Metrics interceptor goes first so its timing covers the logging one
	// as well — the histogram then measures what the client sees.
	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(
			grpcMetrics.UnaryServerInterceptor(),
			logUnaryInterceptor,
		),
		grpc.ChainStreamInterceptor(
			grpcMetrics.StreamServerInterceptor(),
		),
	}
	gs := grpc.NewServer(serverOpts...)

	// Register the service
	pb.RegisterClaimsProviderServer(gs, s)

	// Pre-populate the per-method series with zero values, so a method that
	// has not been called yet still shows up (and a rate() over it is 0,
	// not absent). Must run after registration — it reads the service info.
	grpcMetrics.InitializeMetrics(gs)

	return gs
}

// logUnaryInterceptor logs every unary call with its identity fields and
// duration.
func logUnaryInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	start := time.Now()
	fields := log.Fields{
		"method": info.FullMethod,
	}
	if r, ok := req.(*pb.GetRequest); ok {
		fields["email"] = r.Email
		fields["patreon_user_id"] = r.PatreonUserId
	}
	resp, err := handler(ctx, req)
	fields["took"] = time.Since(start)
	if err != nil {
		log.WithFields(fields).WithError(err).Error("grpc unary call failed")
	} else {
		log.WithFields(fields).Info("grpc unary call succeeded")
	}
	return resp, err
}

// withPanicStack adds the stack of a panic in a cache loader. The cache hands
// such a panic back as *lazymap.PanicError, whose Error() is one line without
// the panic site, so the stack has to be logged explicitly.
func withPanicStack(l *log.Entry, err error) *log.Entry {
	var pe *lazymap.PanicError
	if errors.As(err, &pe) {
		return l.WithField("stack", string(pe.Stack))
	}
	return l
}

// Close stops the gRPC server and releases the listener
func (s *GRPC) Close() error {
	// Attempt graceful stop if server exists
	if s.srv != nil {
		s.srv.GracefulStop()
	}
	// Close the listener if it's open
	if s.ln != nil {
		return s.ln.Close()
	}
	return nil
}

// Get gets claims for a user
func (s *GRPC) Get(ctx context.Context, req *pb.GetRequest) (*pb.GetResponse, error) {
	email := ""
	patreonUserID := ""
	if req != nil {
		email = req.Email
		patreonUserID = req.PatreonUserId
		if req.Fresh {
			s.store.Forget(email, patreonUserID)
		}
	}
	var (
		c          *models.Claims
		cs         []*models.Claims
		lastErr    error
		anySuccess bool
		// The records by key; nil when not asked or failed.
		byPatreon, byEmail *models.Claims
		emailErr           error
	)
	if patreonUserID != "" {
		c, err := s.store.GetByPatreonID(ctx, patreonUserID)
		if err != nil {
			lastErr = err
			withPanicStack(log.WithField("patreon_id", patreonUserID), err).WithError(err).Warn("failed to get claims by patreon id")
		} else {
			anySuccess = true
			byPatreon = c
		}
		if c != nil {
			cs = append(cs, c)
		}
	}
	{
		c, err := s.store.GetByEmail(ctx, email)
		if err != nil {
			lastErr = err
			emailErr = err
			withPanicStack(log.WithField("email", email), err).WithError(err).Warn("failed to get claims by email")
		} else {
			anySuccess = true
			byEmail = c
		}
		if c != nil {
			cs = append(cs, c)
		}
	}
	if !anySuccess {
		log.WithFields(log.Fields{
			"email":      email,
			"patreon_id": patreonUserID,
		}).WithError(lastErr).Error("failed to get claims from store")
		return nil, status.Error(codes.Internal, "failed to get claims")
	}
	if len(cs) == 0 {
		log.WithFields(log.Fields{
			"email":      email,
			"patreon_id": patreonUserID,
		}).Error("no claims found")
		return nil, status.Error(codes.NotFound, "no claims found")
	}

	// Sort claims by tier ID in descending order
	sort.Slice(cs, func(i, j int) bool {
		return cs[i].TierID > cs[j].TierID
	})

	c = cs[0]

	// The friends pass wins only strictly above the best real source.
	winner, passWon := c, false
	if byEmail != nil && byEmail.Pass != nil && byEmail.PassExpiresAt != nil && byEmail.Pass.TierID > c.TierID {
		winner, passWon = byEmail.Pass, true
	}

	tierPeriod, paymentDeclined := s.mergeSafe(byPatreon, byEmail, patreonUserID != "", winner.TierID, passWon)

	// New objects only: the records belong to the cache.
	pass := &pb.Pass{
		Unknown: email != "" && (emailErr != nil || byEmail != nil && byEmail.PassFailed),
	}
	if patreonUserID != "" {
		pass.PaidTierId = paidTierID(byPatreon, byEmail)
	} else {
		pass.PaidTierId = paidTierID(byEmail)
	}
	if passWon {
		pass.ExpiresAt = timestamppb.New(*byEmail.PassExpiresAt)
		pass.RealTier = &pb.Tier{Id: c.TierID, Name: c.TierName}
	}
	if winner.TierID == 0 && byEmail != nil && byEmail.PassEndedAt != nil {
		pass.EndedAt = timestamppb.New(*byEmail.PassEndedAt)
	}

	var trials []*pb.Trial
	for _, t := range s.store.Terms(ctx, winner.TierID) {
		trials = append(trials, &pb.Trial{Kind: pb.TrialKind(t.Kind), Resources: t.Resources, Days: t.Days, MaxGb: t.MaxGB, Rate: t.Rate})
	}

	// Build GRPC response
	return &pb.GetResponse{
		Context: &pb.Context{
			Tier: &pb.Tier{
				Id:   winner.TierID,
				Name: winner.TierName,
			},
			PatreonUserId:   c.PatreonUserID,
			TierPeriod:      tierPeriod,
			PaymentDeclined: paymentDeclined,
			Pass:            pass,
			HadTrial:        hadTrial(winner.TierID, byPatreon, byEmail),
		},
		Claims: &pb.Claims{
			Connection: &pb.Connection{
				Rate: winner.DownloadRate,
			},
			Embed: &pb.Embed{
				NoAds: winner.EmbedNoAds,
			},
			Site: &pb.Site{
				NoAds: winner.SiteNoAds,
			},
			Vault: &pb.Vault{
				Points: winner.VaultPoints,
			},
			Trials: trials,
		},
	}, nil
}

// hadTrial: a free answer and a past trial on any record that was read. A nil
// record (key not asked or its lookup failed) shows no trial.
func hadTrial(final uint32, recs ...*models.Claims) bool {
	if final != 0 {
		return false
	}
	for _, r := range recs {
		if r != nil && r.HadTrial {
			return true
		}
	}
	return false
}

// paidTierID is the highest tier the user really pays for over the asked
// records. nil (unknown) when a lookup failed or its pass read failed; a record
// without a read (empty address) counts as 0.
func paidTierID(recs ...*models.Claims) *uint32 {
	var best uint32
	for _, r := range recs {
		if r == nil || r.PassFailed {
			return nil
		}
		if r.PaidTierID != nil && *r.PaidTierID > best {
			best = *r.PaidTierID
		}
	}
	return &best
}
