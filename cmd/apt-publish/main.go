// Command apt-publish adds .deb files to a signed apt repository stored in an
// S3 bucket (e.g. Garage). Several projects can publish into one repository.
//
//	apt-publish [--dir DIR] PACKAGE.deb...
//
// Configuration comes from the environment:
//
//	APT_S3_ENDPOINT, APT_S3_BUCKET,          the bucket (not needed with --dir)
//	APT_S3_ACCESS_KEY_ID, APT_S3_SECRET_ACCESS_KEY
//	APT_SIGNING_KEY                          ASCII-armored private key
//	APT_SIGNING_KEY_PASSPHRASE               optional
//	APT_S3_REGION (garage), APT_SUITE (stable), APT_COMPONENT (main),
//	APT_ORIGIN / APT_LABEL (apt-repo), APT_KEY_FILE (archive-key.asc)
//
// Exit status: 0 published, 1 failed, 2 usage error, 78 not configured (so
// CI can skip publishing when the secrets are absent).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jsol/deb-tools/internal/apt"
	"github.com/jsol/deb-tools/internal/store"
)

const exitNotConfigured = 78 // EX_CONFIG

func main() {
	os.Exit(run(os.Args[1:]))
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "apt-publish: "+format+"\n", args...)
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func run(args []string) int {
	fs := flag.NewFlagSet("apt-publish", flag.ContinueOnError)
	dir := fs.String("dir", "", "publish into a local directory instead of S3")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: apt-publish [--dir DIR] PACKAGE.deb...")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return 2
	}

	required := []string{"APT_SIGNING_KEY"}
	if *dir == "" {
		required = append(required, "APT_S3_ENDPOINT", "APT_S3_BUCKET", "APT_S3_ACCESS_KEY_ID", "APT_S3_SECRET_ACCESS_KEY")
	}
	var missing []string
	for _, name := range required {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		logf("not configured, skipping (missing: %s)", strings.Join(missing, " "))
		return exitNotConfigured
	}

	var pkgs []*apt.Package
	for _, f := range fs.Args() {
		data, err := os.ReadFile(f)
		if err != nil {
			logf("%v", err)
			return 1
		}
		p, err := apt.ParsePackage(data)
		if err != nil {
			logf("%s: %v", f, err)
			return 1
		}
		pkgs = append(pkgs, p)
	}

	signer, err := apt.NewSigner(os.Getenv("APT_SIGNING_KEY"), []byte(os.Getenv("APT_SIGNING_KEY_PASSPHRASE")))
	if err != nil {
		logf("%v", err)
		return 1
	}

	var st store.Store
	target := *dir
	if *dir != "" {
		st = store.Dir{Root: *dir}
	} else {
		s3, err := store.NewS3(store.S3Config{
			Endpoint:        os.Getenv("APT_S3_ENDPOINT"),
			Region:          env("APT_S3_REGION", "garage"),
			Bucket:          os.Getenv("APT_S3_BUCKET"),
			AccessKeyID:     os.Getenv("APT_S3_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("APT_S3_SECRET_ACCESS_KEY"),
		})
		if err != nil {
			logf("%v", err)
			return 1
		}
		st = s3
		target = "s3 bucket " + os.Getenv("APT_S3_BUCKET")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	origin := env("APT_ORIGIN", "apt-repo")
	opts := apt.Options{
		Suite:     env("APT_SUITE", "stable"),
		Component: env("APT_COMPONENT", "main"),
		Origin:    origin,
		Label:     env("APT_LABEL", origin),
		KeyFile:   env("APT_KEY_FILE", "archive-key.asc"),
		Signer:    signer,
		Logf:      logf,
	}
	logf("publishing to %s (%s/%s), signing with %s", target, opts.Suite, opts.Component, signer.Fingerprint())
	res, err := apt.Publish(ctx, st, opts, pkgs)
	if err != nil {
		if errors.Is(err, apt.ErrConflict) {
			logf("%v", err)
		} else {
			logf("publish failed: %v", err)
		}
		return 1
	}
	var names []string
	for _, p := range pkgs {
		names = append(names, fmt.Sprintf("%s %s (%s)", p.Name, p.Version, p.Arch))
	}
	logf("published %s; updated %s", strings.Join(names, ", "), strings.Join(res.Indexes, ", "))
	return 0
}
