//go:build community

// pulse-admin is the Community Edition server admin's command line for accounts (an internal note
// 06-12-2026-pulse-community-edition-plan.md, §13). It reads the same settings as the server (DATABASE_URL, and
// REDIS_URL so the sessions it ends stop at once) and works on the database directly.
//
//	pulse-admin list-users
//	pulse-admin create-user --email ana@example.com --name "Ana" [--admin] [--password-stdin]
//	pulse-admin reset-password --email ana@example.com [--password-stdin]
//	pulse-admin remove-2fa --email ana@example.com
//	pulse-admin make-admin --email ana@example.com [--revoke]
//	pulse-admin disable --email ana@example.com
//	pulse-admin enable --email ana@example.com
//	pulse-admin set-email --email ana@example.com --new-email ana@example.org
//
// Without --password-stdin, a new password is generated and printed once, for the admin to hand over.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ciphera/pulse-backend/internal/ceauth"
	"github.com/ciphera/pulse-backend/internal/config"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
)

const usage = `pulse-admin: the accounts of this Pulse server.

  list-users
  create-user --email ADDRESS --name NAME [--admin] [--password-stdin]
  reset-password --email ADDRESS [--password-stdin]
  remove-2fa --email ADDRESS
  make-admin --email ADDRESS [--revoke]
  disable --email ADDRESS
  enable --email ADDRESS
  set-email --email ADDRESS --new-email ADDRESS

Without --password-stdin, a new password is generated and printed once.
`

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pulse-admin:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return nil
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	email := fs.String("email", "", "the account's email address")
	name := fs.String("name", "", "the person's name (create-user)")
	admin := fs.Bool("admin", false, "make the new account an admin (create-user)")
	revoke := fs.Bool("revoke", false, "stop the person being an admin (make-admin)")
	newEmail := fs.String("new-email", "", "the new email address (set-email)")
	fromStdin := fs.Bool("password-stdin", false, "read the password from standard input instead of generating one")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	switch cmd {
	case "list-users", "create-user", "reset-password", "remove-2fa", "make-admin", "disable", "enable", "set-email":
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
	}
	if cmd != "list-users" && strings.TrimSpace(*email) == "" {
		return errors.New("--email is required")
	}

	cfg, err := config.LoadDatabase()
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	var rdb redis.Cmdable
	if cfg.RedisURL != "" {
		if opt, err := redis.ParseURL(cfg.RedisURL); err == nil {
			client := redis.NewClient(opt)
			defer client.Close()
			rdb = client
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a := ceauth.NewAdmin(db, rdb)
	if err := a.Check(ctx); err != nil {
		return err
	}

	password := func() (string, bool, error) {
		if *fromStdin {
			line, err := bufio.NewReader(stdin).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return "", false, err
			}
			return strings.TrimRight(line, "\r\n"), false, nil
		}
		p, err := ceauth.GeneratePassword()
		return p, true, err
	}

	switch cmd {
	case "list-users":
		accounts, err := a.List(ctx)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "EMAIL\tNAME\tADMIN\tTWO-STEP\tSTATE\tLAST SIGN-IN")
		for _, i := range accounts {
			state, last := "active", "never"
			if i.Disabled {
				state = "turned off"
			}
			if i.LastSignIn.Valid {
				last = i.LastSignIn.Time.UTC().Format("2006-01-02 15:04 UTC")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", i.Email, i.DisplayName, yesNo(i.IsAdmin), yesNo(i.TwoStep), state, last)
		}
		return w.Flush()
	case "create-user":
		p, generated, err := password()
		if err != nil {
			return err
		}
		u, err := a.Create(ctx, *email, *name, p, *admin)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Account made for %s%s.\n", u.Email, adminNote(u.IsInstanceAdmin))
		printPassword(stdout, p, generated)
	case "reset-password":
		p, generated, err := password()
		if err != nil {
			return err
		}
		if err := a.ResetPassword(ctx, *email, p); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "New password set for %s. Their sessions have ended.\n", *email)
		printPassword(stdout, p, generated)
	case "remove-2fa":
		if err := a.RemoveTwoStep(ctx, *email); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Two-step codes are off for %s. Their sessions have ended.\n", *email)
	case "make-admin":
		if err := a.SetAdmin(ctx, *email, !*revoke); err != nil {
			return err
		}
		if *revoke {
			fmt.Fprintf(stdout, "%s is no longer an admin of this server.\n", *email)
		} else {
			fmt.Fprintf(stdout, "%s is now an admin of this server.\n", *email)
		}
	case "disable":
		if err := a.SetDisabled(ctx, *email, true); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s is turned off and signed out everywhere.\n", *email)
	case "enable":
		if err := a.SetDisabled(ctx, *email, false); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s can sign in again.\n", *email)
	case "set-email":
		if strings.TrimSpace(*newEmail) == "" {
			return errors.New("--new-email is required")
		}
		if err := a.SetEmail(ctx, *email, *newEmail); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "The account of %s now signs in with %s.\n", *email, strings.TrimSpace(*newEmail))
	}
	return nil
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func adminNote(admin bool) string {
	if admin {
		return ", an admin of this server"
	}
	return ""
}

func printPassword(w io.Writer, p string, generated bool) {
	if generated {
		fmt.Fprintf(w, "Password: %s\nIt is shown once. Hand it over safely; it can be changed in the account settings.\n", p)
	}
}
