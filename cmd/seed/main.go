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
	CatalogPath  string
}

func parseArgs(args []string, output io.Writer) (options, error) {
	var opts options
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&opts.ProfilesPath, "profiles", "", "import only the reviewed real-profile JSON array (no credentials)")
	flags.StringVar(&opts.Revision, "revision", "1", "immutable revision for the default fake profiles; change when the runner image changes")
	flags.StringVar(&opts.CatalogPath, "catalog-v2", "", "register a reviewed v2 catalog and preparation evidence atomically")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		return opts, errors.New("seed: unexpected positional arguments")
	}
	catalogSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "catalog-v2" {
			catalogSet = true
		}
	})
	if catalogSet && opts.CatalogPath == "" {
		return opts, errors.New("seed: --catalog-v2 requires a file")
	}
	if opts.CatalogPath != "" {
		conflict := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "profiles" || f.Name == "revision" {
				conflict = true
			}
		})
		if conflict {
			return opts, errors.New("seed: --catalog-v2 is mutually exclusive with --profiles/--revision")
		}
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
	role := "seed"
	if opts.CatalogPath != "" {
		role = "seed-v2"
	}
	c, err := config.Load(role)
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
	if opts.CatalogPath != "" {
		file, openErr := os.Open(opts.CatalogPath)
		if openErr != nil {
			return errors.New("seed: cannot read catalog file")
		}
		defer file.Close()
		raw, readErr := io.ReadAll(io.LimitReader(file, domain.MaxProtocolBytes+1))
		if readErr != nil {
			return errors.New("seed: cannot read catalog file")
		}
		var supplied domain.CatalogRegistration
		if domain.DecodeStrict(raw, &supplied) != nil {
			return errors.New("seed: invalid catalog JSON; only declared non-secret fields accepted")
		}
		result, importErr := s.ImportCatalog(ctx, supplied)
		if importErr != nil {
			return errors.New("seed: invalid or conflicting catalog; transaction rolled back")
		}
		if tx.Commit(ctx) != nil {
			return errors.New("seed: catalog commit failed")
		}
		slog.Info("v2 catalog registered", "datasets", result.Datasets, "profiles", result.Profiles, "evaluators", result.Evaluators)
		return nil
	}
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
