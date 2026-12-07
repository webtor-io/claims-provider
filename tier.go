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

// makeTierCMD is `tier set <email> <tier>`: a manual tier for a technical
// account, run in a pod with its database settings (kubectl exec). Only
// .invalid addresses (services.TierAccountAllowed).
func makeTierCMD() cli.Command {
	return cli.Command{
		Name:  "tier",
		Usage: "Sets the tier of a technical account (an address under .invalid)",
		Subcommands: []cli.Command{{
			Name:      "set",
			Usage:     "Gives <email> the tier <tier> for --for; the tier free removes it",
			ArgsUsage: "<email> <tier>",
			Flags: cs.RegisterPGFlags([]cli.Flag{
				cli.DurationFlag{Name: "for", Usage: "how long the tier holds", Value: 14 * 24 * time.Hour},
			}),
			Action: setTier,
		}},
	}
}

func setTier(c *cli.Context) error {
	if c.NArg() != 2 {
		return errors.New("usage: tier set <email> <tier>")
	}
	if c.Duration("for") <= 0 {
		return errors.New("--for must be positive")
	}
	pg := cs.NewPG(c)
	defer pg.Close()
	db := pg.Get()
	if db == nil {
		return errors.New("database is not configured")
	}
	until := time.Now().Add(c.Duration("for")).UTC()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	name, err := s.SetTier(ctx, db, c.Args().Get(0), c.Args().Get(1), until)
	if err != nil {
		return err
	}
	l := log.WithField("email", c.Args().Get(0)).WithField("tier", name)
	if c.Args().Get(1) != "free" {
		l = l.WithField("until", until.Format(time.RFC3339))
	}
	l.Info("tier set")
	return nil
}
