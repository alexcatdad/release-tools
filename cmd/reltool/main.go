// Command reltool is the shared local release tool invoked from
// application Taskfiles. Releases only ever start from an explicit local
// invocation; nothing here is triggered by or waits on CI.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/alexcatdad/release-tools/internal/calver"
	"github.com/alexcatdad/release-tools/internal/contract"
	"github.com/alexcatdad/release-tools/internal/state"
)

// Set with -ldflags "-X main.version=... -X main.commit=...".
var (
	version = "dev"
	commit  = "unknown"
)

const usage = `usage: reltool <command> [flags]

commands:
  version                          print the tool version
  config validate [--app F] [--local F]
                                   validate an app config and/or local config
  manifest validate FILE           validate a release manifest
  version next [--app F] [--local F]
                                   preview the next version (read-only)
  version encode VERSION           print the build environment for VERSION
  release check|prepare|run|resume|abandon
                                   run a local release (see reltool release)
  state verify|prune               verify state; apply retention
  deploy [VERSION]                 deploy a published version (apps with a deploy target)
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "reltool:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command\n%s", usage)
	}
	switch args[0] {
	case "version":
		if len(args) == 1 {
			_, err := fmt.Fprintf(out, "reltool %s (%s)\n", version, commit)
			return err
		}
		switch args[1] {
		case "next":
			return versionNext(args[2:], out, time.Now())
		case "encode":
			if len(args) != 3 {
				return errors.New("usage: reltool version encode VERSION")
			}
			return versionEncode(args[2], out)
		}
		return fmt.Errorf("unknown version command %q\n%s", args[1], usage)
	case "config":
		if len(args) < 2 || args[1] != "validate" {
			return errors.New("usage: reltool config validate [--app FILE] [--local FILE]")
		}
		return configValidate(args[2:], out)
	case "manifest":
		if len(args) != 3 || args[1] != "validate" {
			return errors.New("usage: reltool manifest validate FILE")
		}
		if _, err := contract.LoadManifest(args[2]); err != nil {
			return fmt.Errorf("%s:\n%w", args[2], err)
		}
		_, err := fmt.Fprintf(out, "%s: ok\n", args[2])
		return err
	case "release":
		return releaseCmd(args[1:], out)
	case "state":
		return stateCmd(args[1:], out)
	case "deploy":
		return deployCmd(args[1:], out)
	case "help", "-h", "--help":
		_, err := io.WriteString(out, usage)
		return err
	}
	return fmt.Errorf("unknown command %q\n%s", args[0], usage)
}

func configValidate(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
	app := fs.String("app", "", "app config `file` (default release.json if present)")
	local := fs.String("local", "", "local config `file` (default $XDG_CONFIG_HOME/release-tools/config.json if present)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *app == "" && exists("release.json") {
		*app = "release.json"
	}
	if *local == "" {
		if p, err := contract.DefaultLocalPath(); err == nil && exists(p) {
			*local = p
		}
	}
	if *app == "" && *local == "" {
		return errors.New("nothing to validate: pass --app and/or --local")
	}
	if *app != "" {
		if _, err := contract.LoadApp(*app); err != nil {
			return fmt.Errorf("%s:\n%w", *app, err)
		}
		if _, err := fmt.Fprintf(out, "%s: ok\n", *app); err != nil {
			return err
		}
	}
	if *local != "" {
		if _, err := contract.LoadLocal(*local); err != nil {
			return fmt.Errorf("%s:\n%w", *local, err)
		}
		if _, err := fmt.Fprintf(out, "%s: ok\n", *local); err != nil {
			return err
		}
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// versionNext previews the version a release would reserve now. It reads
// the ledger without locking or writing, so it is safe in release:check.
func versionNext(args []string, out io.Writer, now time.Time) error {
	fs := flag.NewFlagSet("version next", flag.ContinueOnError)
	appPath := fs.String("app", "release.json", "app config `file`")
	localPath := fs.String("local", "", "local config `file` (default $XDG_CONFIG_HOME/release-tools/config.json)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	app, err := contract.LoadApp(*appPath)
	if err != nil {
		return fmt.Errorf("%s:\n%w", *appPath, err)
	}
	if *localPath == "" {
		if *localPath, err = contract.DefaultLocalPath(); err != nil {
			return err
		}
	}
	local, err := contract.LoadLocal(*localPath)
	if err != nil {
		return fmt.Errorf("%s:\n%w", *localPath, err)
	}
	root, err := local.ResolvedStateDir()
	if err != nil {
		return err
	}
	v, err := state.Store{Root: root, Coordinator: local.Coordinator}.Preview(app.App, app.Migration, now)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, v)
	return err
}

func versionEncode(s string, out io.Writer) error {
	v, err := calver.Parse(s)
	if err != nil {
		return err
	}
	ids, err := calver.Encode(v, time.Now(), "")
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, kv := range ids.Env() {
		if strings.HasPrefix(kv, "RELEASE_DATE=") || strings.HasPrefix(kv, "RELEASE_COMMIT=") {
			continue // only known once a version is reserved
		}
		b.WriteString(kv + "\n")
	}
	_, err = io.WriteString(out, b.String())
	return err
}
