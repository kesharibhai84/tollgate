// Command gwctl manages Tollgate API keys in Postgres.
//
//	gwctl migrate
//	gwctl key create -tenant acme-jp [-name laptop]
//	gwctl key revoke -prefix Ab3dE5gH
//	gwctl key list -tenant acme-jp
//
// The database URL is read from the DATABASE_URL environment variable (or
// the one named by -db-env), never from a flag, so it stays out of shell
// history. A new key is printed once, on stdout; only its hash is stored.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"text/tabwriter"
	"time"

	"github.com/kesharibhai84/tollgate/internal/store"
)

// errUsage is returned for an unknown or incomplete command.
var errUsage = errors.New(`usage:
  gwctl migrate
  gwctl key create -tenant <id> [-name <label>]
  gwctl key revoke -prefix <prefix>
  gwctl key list -tenant <id>`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gwctl:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	cmd := args[0]
	if cmd == "key" {
		if len(args) < 2 {
			return errUsage
		}
		cmd, args = "key "+args[1], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbEnv := fs.String("db-env", "DATABASE_URL", "environment variable holding the Postgres URL")
	tenant := fs.String("tenant", "", "tenant id")
	name := fs.String("name", "", "a label for the key, such as where it is used")
	prefix := fs.String("prefix", "", "the key's prefix (the 8 characters after sk-gw-)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	url := os.Getenv(*dbEnv)
	if url == "" {
		return fmt.Errorf("%s is not set", *dbEnv)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	db, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		return err
	}

	switch cmd {
	case "migrate":
		fmt.Fprintln(stderr, "migrations applied")
	case "key create":
		if *tenant == "" {
			return errors.New("-tenant is required")
		}
		k, err := db.CreateKey(ctx, *tenant, *name)
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "created key %s for tenant %s; it is shown once and not stored:\n", k.Prefix, *tenant)
		fmt.Fprintln(stdout, k.Secret)
	case "key revoke":
		if *prefix == "" {
			return errors.New("-prefix is required")
		}
		if err := db.RevokeKey(ctx, *prefix); err != nil {
			return fmt.Errorf("revoke %s: %w", *prefix, err)
		}
		fmt.Fprintf(stderr, "revoked key %s (gateways stop accepting it within their cache TTL)\n", *prefix)
	case "key list":
		if *tenant == "" {
			return errors.New("-tenant is required")
		}
		keys, err := db.ListKeys(ctx, *tenant)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PREFIX\tNAME\tCREATED\tREVOKED")
		for _, k := range keys {
			revoked := "-"
			if k.RevokedAt != nil {
				revoked = k.RevokedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k.Prefix, k.Name, k.CreatedAt.UTC().Format(time.RFC3339), revoked)
		}
		return tw.Flush()
	default:
		return errUsage
	}
	return nil
}
