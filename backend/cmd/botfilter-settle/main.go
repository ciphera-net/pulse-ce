// Command botfilter-settle runs one pass of the bot filter's end-of-visit loop over the last N days,
// with the same code the server's loop runs every five minutes over two. It exists for one job: to
// re-judge history when the rules change (the switch re-judged 30 days; design
// an internal note, D4).
//
// Read-only unless -apply. Run it inside a pulse-backend pod, which has the environment it reads:
//
//	/app/botfilter-settle -days 30          # what it would hold and release, by rule
//	/app/botfilter-settle -days 30 -apply   # write the holds and the day-state markers
//
// The day-state builder rebuilds every day a marker touches, so an -apply over many days is
// ClickHouse work: run it outside 13:00–20:30 UTC.
//
// With -hold it places a MANUAL hold instead (hold.go): it holds the named visits of one site that no
// rule filters, under botfilter.ManualVerdictID(), until an operator gives them back on the Warden page.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	_ "github.com/lib/pq"
)

func main() { os.Exit(run()) }

func run() int {
	days := flag.Int("days", 30, "judge visits whose first event is in the last N UTC days (today included)")
	apply := flag.Bool("apply", false, "write; without this the run only reports")
	h := holdFlags()
	flag.Parse()
	if *h.hold {
		return runHold(h, *apply, os.Stdin, os.Stdout, os.Stderr, time.Now().UTC())
	}
	if *days < 1 || *days > 90 {
		fmt.Fprintln(os.Stderr, "-days must be between 1 and 90")
		return 2
	}
	ch, db, code := open()
	if ch == nil {
		return code
	}
	defer ch.Close()
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	settler := botfiltersettle.New(ch, botfiltersettle.SitesToSkip(db.GetDB), botfiltersettle.Released(db.GetDB))
	settler.Cities = botfiltersettle.CitiesKept(db.GetDB)
	st, err := settler.Pass(ctx, *days, *apply)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	verb, released := "would hold", "would release"
	if *apply {
		verb, released = "held", "released"
	}
	fmt.Printf("judged %d visits over %d days (%d still in progress)\n", st.Visits, *days, st.Waiting)
	for _, r := range botfilter.Rules {
		if n := st.Filtered[r]; n > 0 {
			fmt.Printf("  filtered by %-22s %6d\n", r, n)
		}
	}
	fmt.Printf("%s %d new visits; %s %d\n", verb, st.Added, released, st.Released)
	return 0
}

// open connects to ClickHouse as the writer identity and to Postgres, from the pod's environment. On failure it
// returns nils and the exit code.
func open() (chdriver.Conn, *database.Client, int) {
	addr, user := os.Getenv("CLICKHOUSE_ADDR"), os.Getenv("CLICKHOUSE_WRITER_USERNAME")
	if addr == "" || user == "" {
		fmt.Fprintln(os.Stderr, "CLICKHOUSE_ADDR and CLICKHOUSE_WRITER_USERNAME are required (run it in a pulse-backend pod)")
		return nil, nil, 2
	}
	dbName := os.Getenv("CLICKHOUSE_DATABASE")
	if dbName == "" {
		dbName = "pulse"
	}
	ch, err := botfiltersettle.OpenClickHouse(botfiltersettle.Config{
		Addr: strings.Split(addr, ","), Database: dbName, Username: user, Password: os.Getenv("CLICKHOUSE_WRITER_PASSWORD"),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil, nil, 1
	}
	cfg, err := config.LoadDatabase()
	if err != nil {
		ch.Close()
		fmt.Fprintln(os.Stderr, err)
		return nil, nil, 1
	}
	db, err := database.NewClient(cfg)
	if err != nil {
		ch.Close()
		fmt.Fprintln(os.Stderr, err)
		return nil, nil, 1
	}
	return ch, db, 0
}
