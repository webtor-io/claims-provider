package main

import (
	"context"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	s "github.com/webtor-io/claims-provider/services"
	cs "github.com/webtor-io/common-services"
)

func makeServeCMD() cli.Command {
	serveCmd := cli.Command{
		Name:    "serve",
		Aliases: []string{"s"},
		Usage:   "Serves web server",
		Action:  serve,
	}
	configureServe(&serveCmd)
	return serveCmd
}

func configureServe(c *cli.Command) {
	c.Flags = cs.RegisterProbeFlags(c.Flags)
	c.Flags = cs.RegisterPromFlags(c.Flags)
	c.Flags = s.RegisterGRPCFlags(c.Flags)
	c.Flags = s.RegisterStoreFlags(c.Flags)
	c.Flags = cs.RegisterPGFlags(c.Flags)
}

// checkDB fails when the configured database does not answer. The pod counts as
// ready once the gRPC port is open, so without this a rolling update with a
// wrong database setting replaces every healthy pod.
func checkDB(pg *cs.PG) error {
	db := pg.Get()
	if db == nil { // no PG_HOST
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Wrap(db.Ping(ctx), "failed to reach the database")
}

func serve(c *cli.Context) error {
	// Setting DB
	pg := cs.NewPG(c)
	defer pg.Close()
	if err := checkDB(pg); err != nil {
		return err
	}

	var servers []cs.Servable

	// Setting Probe
	probe := cs.NewProbe(c)
	servers = append(servers, probe)
	defer probe.Close()

	// Setting Prom — /metrics on its own port, exposing the default registry
	// the gRPC interceptors and store lookups write into.
	prom := cs.NewProm(c)
	if prom != nil {
		servers = append(servers, prom)
		defer prom.Close()
	}

	// Setting Store
	store := s.NewStore(c, pg)

	// Setting GRPC
	grpc := s.NewGRPC(c, store)
	servers = append(servers, grpc)
	defer func(grpc *s.GRPC) {
		_ = grpc.Close()
	}(grpc)

	// Setting Serve
	serve := cs.NewServe(servers...)

	// And SERVE!
	err := serve.Serve()
	if err != nil {
		log.WithError(err).Error("got server error")
	}
	return err
}
