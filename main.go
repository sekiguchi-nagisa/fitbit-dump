package main

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"

	"github.com/alecthomas/kong"
	_ "github.com/mattn/go-sqlite3"
)

// exit codes of the command.
const (
	// exitFailure is any error other than a rejected refresh token.
	exitFailure = 1
	// exitAuthRequired means the refresh token is no longer accepted and the
	// access token JSON has to be replaced by re-authenticating. It is distinct
	// so that a cron job can tell a needed re-authentication from a transient
	// failure and notify someone.
	exitAuthRequired = 2
)

var CLI struct {
	Version kong.VersionFlag `short:"v" help:"Show version information"`
	Env     string           `short:"e" required:"" help:"Set access token JSON file"`
	Debug   bool             `optional:"" default:"false" help:"Set debug mode"`

	// Dump is the default command, so that the flags can be given without
	// naming the command.
	Dump dumpCmd `cmd:"" default:"withargs" help:"Dump steps into the output file"`
	Auth authCmd `cmd:"" help:"Obtain a new access token JSON by re-authenticating"`
}

// dumpCmd fetches steps and saves them.
type dumpCmd struct {
	Output   string `short:"o" required:"" help:"Set output file"`
	Duration string `short:"d" optional:"" default:"1m" help:"Set duration (1d, 1w, 1m, 1y)"`
}

var version = "" // for version embedding (specified like "-X main.version=v0.1.0")

func getVersion() string {
	info, ok := debug.ReadBuildInfo()
	if ok {
		rev := "unknown"
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				rev = setting.Value
				break
			}
		}
		var v = info.Main.Version
		if version != "" { // set by "-X main.version=v0.1.0"
			v = version
		}
		return fmt.Sprintf("%s (%s)", v, rev)
	} else {
		return "(unknown)"
	}
}

func main() {
	ctx := kong.Parse(&CLI, kong.UsageOnError(), kong.Vars{"version": getVersion()})
	if CLI.Version {
		fmt.Println(getVersion())
		os.Exit(0)
	}
	var err error
	if ctx.Command() == "auth" {
		err = runAuth(&CLI.Auth)
	} else {
		err = run(&CLI.Dump)
	}
	if err != nil {
		slog.Error(err.Error())
	}
	os.Exit(exitCode(err))
}

// exitCode maps the result of a run to the exit status of the process. An
// expired refresh token gets its own status, so that a scheduled job can tell a
// needed re-authentication from a transient failure.
func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case isRefreshTokenExpired(err):
		return exitAuthRequired
	default:
		return exitFailure
	}
}

func run(cmd *dumpCmd) error {
	// serialize concurrent runs, because each of them refreshes and rewrites the
	// access token JSON
	defer lockToken(CLI.Env)()

	// get access_token
	credential, err := LoadToken(CLI.Env)
	if err != nil {
		return fmt.Errorf("error LoadToken: %w", err)
	}
	// the access token is always refreshed, because the expiry recorded in the
	// access token JSON is not reliable
	updated, err := credential.Refresh(CLI.Debug)
	if err != nil {
		return fmt.Errorf("error Refresh: %w", err)
	}
	if updated {
		// save new credential
		if err = SaveToken(CLI.Env, credential); err != nil {
			return fmt.Errorf("error SaveToken: %w", err)
		}
	}

	// get steps
	out, err := GetSteps(credential, cmd.Duration, CLI.Debug)
	if err != nil && isUnauthorized(err) && credential.RefreshToken != "" {
		// the refreshed access token was rejected; refresh it once more and retry.
		if CLI.Debug {
			fmt.Println("The access token was rejected, refreshing it ...")
		}
		if _, refreshErr := credential.Refresh(CLI.Debug); refreshErr != nil {
			return fmt.Errorf("error Refresh: %w", refreshErr)
		}
		if err = SaveToken(CLI.Env, credential); err != nil {
			return fmt.Errorf("error SaveToken: %w", err)
		}
		out, err = GetSteps(credential, cmd.Duration, CLI.Debug)
	}
	if err != nil {
		return fmt.Errorf("error GetSteps: %w", err)
	}
	if CLI.Debug {
		fmt.Println("Successfully fetched steps:")
		for _, step := range out {
			fmt.Printf("%s %s\n", step.Day, step.Steps)
		}
	}

	// save to DB
	db, err := sql.Open("sqlite3", cmd.Output)
	if err != nil {
		return fmt.Errorf("error Open: %w", err)
	}
	defer func(conn *sql.DB) {
		_ = conn.Close()
	}(db)
	if err = InsertSteps(db, out); err != nil {
		return fmt.Errorf("error InsertSteps: %w", err)
	}
	return nil
}
