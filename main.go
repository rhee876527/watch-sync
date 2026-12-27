package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"
)

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "sync", "dry-run", "report", "import-trakt", "reset":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		db := fs.String("db", defaultDB(), "sqlite database path")
		dev := fs.Bool("dev", false, "use seeded demo services instead of real ones")
		noCache := fs.Bool("no-cache", false, "disable the content cache (always refetch metadata)")
		traktZip := fs.String("file", "", "path to a Trakt data-export ZIP (import-trakt)")
		fs.Parse(args)
		metaCacheDisabled = *noCache
		runSimple(cmd, *db, *dev, *traktZip)
	case "push":
		fs := flag.NewFlagSet("push", flag.ExitOnError)
		db := fs.String("db", defaultDB(), "sqlite database path")
		dev := fs.Bool("dev", false, "use seeded demo services instead of real ones")
		noCache := fs.Bool("no-cache", false, "disable the content cache (always refetch metadata)")
		mirror := fs.Bool("mirror", false, "destructive mirror (may unwatch)")
		fs.Parse(args)
		metaCacheDisabled = *noCache
		rest := fs.Args()
		if len(rest) != 2 {
			fmt.Fprintln(os.Stderr, "usage: watch-sync push <from> <to> [--mirror]")
			os.Exit(2)
		}
		runPush(*db, rest[0], rest[1], *mirror, *dev)
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		db := fs.String("db", defaultDB(), "sqlite database path")
		addr := fs.String("addr", "127.0.0.1:7331", "listen address")
		dev := fs.Bool("dev", false, "use seeded demo services instead of real ones")
		noCache := fs.Bool("no-cache", false, "disable the content cache (always refetch metadata)")
		fs.Parse(args)
		metaCacheDisabled = *noCache
		runServe(*db, *addr, *dev)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
}

func defaultDB() string {
	if v := os.Getenv("WATCH_SYNC_DB"); v != "" {
		return v
	}
	return "watch-sync.db"
}

const devDBPath = ":memory:"

// openStore opens the sqlite store for a command. -dev always uses a fresh
// in-memory store: the configured database is never opened, since opening it
// already runs migrations/backfills and dev must not read or mutate real data.
func openStore(dbPath string, dev bool) (*Store, error) {
	if dev {
		dbPath = devDBPath
	}
	st, err := OpenStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dbPath, err)
	}
	return st, nil
}

func newEngine(dbPath string, dev bool) (*Engine, *Store, error) {
	st, err := openStore(dbPath, dev)
	if err != nil {
		return nil, nil, err
	}
	configureTMDB(st)
	eng := &Engine{Store: st}
	eng.Services = func(s *Store) func(string) (Service, bool) {
		return makeClientFunc(s, dev)
	}
	return eng, st, nil
}

func runSimple(cmd, dbPath string, dev bool, traktZip string) {
	eng, st, err := newEngine(dbPath, dev)
	if err != nil {
		log.Fatalf("%v", err)
	}
	defer st.Close()
	ctx := context.Background()

	switch cmd {
	case "reset":
		if err := st.Reset(); err != nil {
			log.Fatalf("reset: %v", err)
		}
		fmt.Println("reset: cleared synced_items + library_items (settings kept)")
		return
	case "report":
		rows, err := st.ListLibrary("", "", "")
		if err != nil {
			log.Fatalf("report: %v", err)
		}
		for _, r := range rows {
			fmt.Printf("%s | %s | %s\n", r.Type, r.Title, r.ProviderID)
		}
		fmt.Printf("%d items\n", len(rows))
		return
	case "sync", "dry-run":
		res := eng.RunNow(ctx, cmd == "dry-run")
		eng.log(res)
		if res.DryRun {
			fmt.Printf("done in %s: pulled=%d would-push=%d skipped=%d failed=%d\n",
				res.Duration.Round(0), res.Pulled, len(res.PushedList), res.Skipped, res.Failed)
		} else {
			fmt.Printf("done in %s: pulled=%d pushed=%d skipped=%d failed=%d\n",
				res.Duration.Round(0), res.Pulled, res.Pushed, res.Skipped, res.Failed)
		}
	case "import-trakt":
		if traktZip == "" {
			log.Fatalf("import-trakt needs -file <path>: the export ZIP from trakt.tv → Settings → Data → Export now")
		}
		n, err := importTraktZip(traktZip, st)
		if err != nil {
			log.Fatalf("trakt import: %v", err)
		}
		fmt.Printf("imported %d trakt items\n", n)
	}
}

func runPush(dbPath, from, to string, mirror, dev bool) {
	eng, st, err := newEngine(dbPath, dev)
	if err != nil {
		log.Fatalf("%v", err)
	}
	defer st.Close()
	target, ok := eng.Client(to)
	if !ok {
		log.Fatalf("target %q not configured", to)
	}
	if from != "library" {
		// Manual pushes always come from the app's library (§7): the UI
		// refreshes first, then pushes. "from" is accepted for parity with
		// the CLI contract but the source of truth is the library.
		fmt.Printf("note: manual push always uses the merged library (source of truth)\n")
	}
	kind := "force_monotonic"
	if mirror {
		kind = "mirror"
	}
	res := &RunResult{StartedAt: time.Now()}
	eng.pushTarget(context.Background(), target, kind, false, res, nil)
	eng.log(res)
	fmt.Printf("done in %s: pushed=%d failed=%d\n", res.Duration, res.Pushed, res.Failed)
}

func usage() {
	fmt.Print(`watch-sync — personal media watch sync

Usage:
  watch-sync sync          pull all sources, run enabled auto-push (forward-only)
  watch-sync dry-run       show pending changes only
  watch-sync report        emit the merged watch/collection report
  watch-sync import-trakt -file <zip>   one-shot Trakt ZIP history import
  watch-sync push <from> <to> [--mirror]   manual push (--mirror is destructive)
  watch-sync serve         start the local PWA web UI (config surface)
  watch-sync reset         clear synced_items + library_items (keeps settings)

Flags:  -db <path>   sqlite database (default: $WATCH_SYNC_DB or ./watch-sync.db)
        -dev         use seeded demo services and an ephemeral in-memory database
                     (ignores -db and WATCH_SYNC_DB; real credentials/data untouched)
        -no-cache    disable the content cache: every read refetches metadata
                     from the live sources (dev use)
        -file <path> Trakt data-export ZIP (required for import-trakt)
`)
}
