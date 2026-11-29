// Command site-publish mirrors a built static site into an S3 bucket that is
// served as a website (e.g. by Garage's web endpoint).
//
//	site-publish [--dry-run] [--allow-mass-delete] [--dir TARGET] SITE_DIR
//
// Only changed files are uploaded (compared by MD5); files that no longer
// exist are deleted. Configuration comes from the environment:
//
//	SITE_S3_BUCKET                      the bucket (Garage: named after the domain)
//	SITE_S3_ENDPOINT                    e.g. https://s3.example.com (not with --dir)
//	SITE_S3_ACCESS_KEY_ID, SITE_S3_SECRET_ACCESS_KEY
//	SITE_S3_REGION                      default garage
//
// Exit status: 0 published, 1 failed, 2 usage error, 78 not configured (so CI
// can skip publishing when the secrets are absent).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jsol/deb-tools/internal/site"
	"github.com/jsol/deb-tools/internal/store"
)

const exitNotConfigured = 78 // EX_CONFIG

func main() { os.Exit(run(os.Args[1:])) }

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "site-publish: "+format+"\n", args...)
}

func run(args []string) int {
	fs := flag.NewFlagSet("site-publish", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "show what would be uploaded and deleted")
	massDelete := fs.Bool("allow-mass-delete", false, "allow deleting more than half of the bucket")
	dir := fs.String("dir", "", "mirror into a local directory instead of S3 (for testing)")
	verbose := fs.Bool("v", false, "log every file")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: site-publish [--dry-run] [--allow-mass-delete] [--dir TARGET] SITE_DIR")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}

	var st store.SyncStore
	target := *dir
	if *dir != "" {
		st = store.Dir{Root: *dir}
	} else {
		var missing []string
		for _, name := range []string{"SITE_S3_BUCKET", "SITE_S3_ENDPOINT", "SITE_S3_ACCESS_KEY_ID", "SITE_S3_SECRET_ACCESS_KEY"} {
			if os.Getenv(name) == "" {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			logf("not configured, skipping (missing: %s)", strings.Join(missing, " "))
			return exitNotConfigured
		}
		region := os.Getenv("SITE_S3_REGION")
		if region == "" {
			region = "garage"
		}
		s3, err := store.NewS3(store.S3Config{
			Endpoint:        os.Getenv("SITE_S3_ENDPOINT"),
			Region:          region,
			Bucket:          os.Getenv("SITE_S3_BUCKET"),
			AccessKeyID:     os.Getenv("SITE_S3_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("SITE_S3_SECRET_ACCESS_KEY"),
		})
		if err != nil {
			logf("%v", err)
			return 1
		}
		st, target = s3, "bucket "+os.Getenv("SITE_S3_BUCKET")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts := site.Options{DryRun: *dryRun, AllowMassDelete: *massDelete}
	if *verbose || *dryRun {
		opts.Logf = logf
	}
	res, err := site.Sync(ctx, st, fs.Arg(0), opts)
	if err != nil {
		logf("%v", err)
		return 1
	}
	verb := "published"
	if *dryRun {
		verb = "dry run"
	}
	logf("%s %s to %s: %d uploaded, %d deleted, %d unchanged",
		verb, fs.Arg(0), target, len(res.Uploaded), len(res.Deleted), res.Unchanged)
	return 0
}
