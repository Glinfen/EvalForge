package main

import (
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	opts, err := parseArgs(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		err = run(opts)
	}
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

type options struct {
	ProfilesPath string
	Revision     string
}

func parseArgs(args []string, output io.Writer) (options, error) {
	var opts options
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&opts.ProfilesPath, "profiles", "", "import only the reviewed real-profile JSON array (no credentials)")
	flags.StringVar(&opts.Revision, "revision", "1", "immutable revision for the default fake profiles; change when the runner image changes")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		return opts, errors.New("seed: unexpected positional arguments")
	}
	if opts.ProfilesPath != "" {
		var revisionSet bool
		flags.Visit(func(f *flag.Flag) { revisionSet = revisionSet || f.Name == "revision" })
		if revisionSet {
			return opts, errors.New("seed: --revision is only for default profiles; imported profiles declare their own revision")
		}
	}
	return opts, nil
}

func run(opts options) error {
	c, err := config.Load("seed")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := platform.OpenPool(ctx, c.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err = platform.CheckSchema(ctx, pool); err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("seed: begin failed")
	}
	defer tx.Rollback(ctx)
	s := store.New(tx)
	var d domain.Dataset
	fakeCount, importedCount := 0, 0
	if opts.ProfilesPath == "" {
		var profiles []domain.Profile
		d, profiles, err = s.SeedMVPRevision(ctx, c.RunnerImage, opts.Revision)
		if err != nil {
			return fmt.Errorf("seed: dataset/profile conflict or invalid configuration; changed default profiles require a new --revision")
		}
		fakeCount = len(profiles)
	} else {
		// Explicit imports do not touch the dataset or default fake revisions.
		file, err := os.Open(opts.ProfilesPath)
		if err != nil {
			return fmt.Errorf("seed: cannot read profiles file")
		}
		defer file.Close()
		var supplied []domain.Profile
		decoder := json.NewDecoder(file)
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&supplied); err != nil {
			return fmt.Errorf("seed: invalid profiles JSON (only declared non-secret fields accepted)")
		}
		if len(supplied) == 0 || decoder.Decode(new(any)) != io.EOF {
			return fmt.Errorf("seed: expected one non-empty profiles JSON array")
		}
		for _, p := range supplied {
			if p.SourceKind != "real" || p.RunnerImageID != c.RunnerImage {
				return fmt.Errorf("seed: real profile must bind configured image identity")
			}
			if _, err = s.SeedProfile(ctx, p); err != nil {
				return fmt.Errorf("seed: invalid or conflicting real profile")
			}
		}
		importedCount = len(supplied)
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("seed: commit failed")
	}
	slog.Info("seed complete", "dataset_id", d.ID, "cases", len(d.Manifest.Tasks), "fake_profiles", fakeCount, "imported_profiles", importedCount)
	return nil
}
