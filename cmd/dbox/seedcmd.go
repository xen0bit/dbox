package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/xen0bit/dbox/internal/cache"
	"github.com/xen0bit/dbox/internal/decide"
)

// seedPath is where the seed library lives: $DBOX_SEED, else the cache dir.
func seedPath() string {
	if p := os.Getenv("DBOX_SEED"); p != "" {
		return p
	}
	return filepath.Join(cacheDir(), "seed.db")
}

func init() {
	register("seed", "build the seed library from opencode databases: dbox seed [-out PATH] corpus/*.db", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("seed", flag.ExitOnError)
		out := fs.String("out", seedPath(), "the seed library to write (replaced)")
		minSeen := fs.Int("min", 2, "keep templates seen at least this often")
		all := fs.Bool("all", false, "include the held-out sessions (one in ten, kept out for dbox cache eval)")
		fs.Parse(args)
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: dbox seed [-out PATH] OPENCODE.db...")
		}
		h := cache.NewHarvest()
		for _, src := range fs.Args() {
			start := time.Now()
			s, err := cache.OpenSource(src)
			if err != nil {
				return err
			}
			before := h.Calls
			err = s.Each(ctx, func(e cache.Event) error { h.Add(e, *all); return nil })
			s.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", src, err)
			}
			fmt.Fprintf(os.Stderr, "%s: %d calls in %v\n", src, h.Calls-before, time.Since(start).Round(time.Second))
		}
		tmp := *out + ".tmp"
		os.Remove(tmp)
		os.MkdirAll(filepath.Dir(*out), 0o755)
		d, err := cache.Open(tmp, "")
		if err != nil {
			return err
		}
		kept, err := h.Write(ctx, d, *minSeen)
		d.Close()
		if err != nil {
			return err
		}
		os.Remove(tmp + "-wal")
		os.Remove(tmp + "-shm")
		if err := os.Rename(tmp, *out); err != nil {
			return err
		}
		fmt.Printf("seed %s: %d sessions (%d held out), %d calls, %d skipped; %d templates, %d kept (seen %d+ times)\n",
			*out, h.Sessions, h.Held, h.Calls, h.Skipped, h.Templates(), kept, *minSeen)
		return nil
	})
}

func init() {
	register("cache", "the tool-call cache: dbox cache eval [-d1] [-sessions N] corpus/opencode.db", func(ctx context.Context, args []string) error {
		if len(args) == 0 || args[0] != "eval" {
			return fmt.Errorf("usage: dbox cache eval [flags] OPENCODE.db")
		}
		fs := flag.NewFlagSet("cache eval", flag.ExitOnError)
		seed := fs.String("seed", seedPath(), "seed library (\"\": none)")
		withD1 := fs.Bool("d1", false, "rank with d1 (in-process)")
		sessions := fs.Int("sessions", 100, "held-out sessions to replay (0: all)")
		rankMax := fs.Int("rank-max", 300, "calls to rank with d1 (0: all)")
		templates := fs.Int("templates", 0, "candidate templates (default 12)")
		options := fs.Int("options", 0, "concrete calls d1 chooses among (default 16)")
		misses := fs.String("misses", "", "write near misses to this file")
		guess := fs.Bool("guess", false, "also offer calls the project never made (seed templates filled from the context)")
		recall := fs.Int("recall", 0, "earlier project commands the context points at, added to the options")
		warm := fs.Bool("warm", false, "each project's earlier sessions teach its library first (a returning user)")
		fs.Parse(args[1:])
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: dbox cache eval [flags] OPENCODE.db")
		}
		src, err := cache.OpenSource(fs.Arg(0))
		if err != nil {
			return err
		}
		defer src.Close()
		src.Outputs = true
		dir, err := os.MkdirTemp("", "dbox-cache-eval-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		o := cache.EvalOptions{Seed: *seed, Sessions: *sessions, RankMax: *rankMax, Dir: dir, Warm: *warm, Recall: *recall,
			Opts: cache.Options{Templates: *templates, Options: *options, Guess: *guess},
			Log:  func(f string, a ...any) { fmt.Fprintf(os.Stderr, f, a...) }}
		if *misses != "" {
			f, err := os.Create(*misses)
			if err != nil {
				return err
			}
			defer f.Close()
			o.Misses = f
		}
		if *withD1 {
			d := &decide.D1{Opts: decide.Options()}
			if _, err := d.Open(ctx); err != nil {
				return err
			}
			o.Model = d
		}
		start := time.Now()
		es, err := cache.Eval(ctx, src, o)
		if err != nil {
			return err
		}
		fmt.Print(es.Report())
		fmt.Printf("  (%v)\n", time.Since(start).Round(time.Second))
		return nil
	})
}
