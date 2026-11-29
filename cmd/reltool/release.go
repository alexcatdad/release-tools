package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/alexcatdad/release-tools/internal/contract"
	"github.com/alexcatdad/release-tools/internal/gitx"
	"github.com/alexcatdad/release-tools/internal/release"
	"github.com/alexcatdad/release-tools/internal/state"
)

const releaseUsage = `usage: reltool release <check|prepare|run|resume|abandon VERSION> [flags]

  check     read-only preflight: clean tree, next version, targets, disk
  prepare   reserve a version, run checks, build, sign-verify and notarize
  run       prepare, then publish a verified release (GitHub or Forgejo) and update the tap
  resume    continue the unfinished release (publication only if already started)
  abandon   give up an unpublished reserved version

flags:
  --app FILE        app config (default release.json)
  --local FILE      local config (default $XDG_CONFIG_HOME/release-tools/config.json)
  --rev REV         commit to release (default HEAD)
  --task-exe PATH   Go Task executable (pass {{.TASK_EXE}} from a Taskfile)
  --workers         check, prepare, run, resume: also build runs: any targets on
                    capable SSH workers, falling back to the coordinator
`

func releaseCmd(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("missing release command\n%s", releaseUsage)
	}
	sub, args := args[0], args[1:]
	var ver string
	if sub == "abandon" {
		if len(args) == 0 {
			return errors.New("usage: reltool release abandon VERSION [flags]")
		}
		ver, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("release "+sub, flag.ContinueOnError)
	appPath := fs.String("app", "release.json", "")
	localPath := fs.String("local", "", "")
	rev := fs.String("rev", "HEAD", "")
	taskExe := fs.String("task-exe", "", "")
	useWorkers := fs.Bool("workers", false, "")
	fs.Usage = func() { fmt.Fprint(fs.Output(), releaseUsage) }
	if err := fs.Parse(args); err != nil {
		return err
	}

	r, err := newRunner(*appPath, *localPath, *taskExe, out)
	if err != nil {
		return err
	}
	r.UseWorkers = *useWorkers
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch sub {
	case "check":
		rep, err := r.Check(ctx, *rev)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "commit   %s\nversion  %s\n", rep.Commit, rep.Version)
		for _, n := range rep.Notes {
			fmt.Fprintf(out, "note     %s\n", n)
		}
		if err := rep.Err(); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "ready")
		return err
	case "prepare":
		m, err := r.Prepare(ctx, *rev)
		return summarize(out, m, err)
	case "run":
		m, err := r.Run(ctx, *rev)
		return summarize(out, m, err)
	case "resume":
		m, err := r.Resume(ctx)
		return summarize(out, m, err)
	case "abandon":
		if err := r.Abandon(ctx, ver); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "%s abandoned\n", ver)
		return err
	}
	return fmt.Errorf("unknown release command %q\n%s", sub, releaseUsage)
}

func newRunner(appPath, localPath, taskExe string, out io.Writer) (*release.Runner, error) {
	app, err := contract.LoadApp(appPath)
	if err != nil {
		return nil, fmt.Errorf("%s:\n%w", appPath, err)
	}
	if localPath == "" {
		if localPath, err = contract.DefaultLocalPath(); err != nil {
			return nil, err
		}
	}
	local, err := contract.LoadLocal(localPath)
	if err != nil {
		return nil, fmt.Errorf("%s:\n%w", localPath, err)
	}
	root, err := local.ResolvedStateDir()
	if err != nil {
		return nil, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return &release.Runner{
		App: app, Local: local,
		Store:   state.Store{Root: root, Coordinator: local.Coordinator},
		Repo:    gitx.Repo{Dir: wd},
		TaskExe: taskExe, ToolVersion: version, ToolCommit: commit,
		Out: out,
	}, nil
}

func summarize(out io.Writer, m *contract.Manifest, err error) error {
	if m != nil {
		fmt.Fprintf(out, "%s %s: %s\n", m.App, m.Version, m.State)
		if m.Release != nil && m.Release.URL != "" {
			fmt.Fprintf(out, "  release %s\n", m.Release.URL)
		}
		for _, t := range m.Targets {
			for _, a := range t.Artifacts {
				fmt.Fprintf(out, "  %s  %s\n", a.SHA256, a.Name)
			}
		}
	}
	return err
}

const opsUsage = `usage:
  reltool state verify [--app F] [--local F]          check ledger, manifests and local artifact hashes
  reltool state prune [--apply] [--app F] [--local F] apply retention (dry run without --apply)
  reltool deploy [VERSION] [--app F] [--local F] [--task-exe P]
                                                      run the app's deploy task for a published version
`

func stateCmd(args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "verify" && args[0] != "prune") {
		return fmt.Errorf("unknown state command\n%s", opsUsage)
	}
	sub := args[0]
	fs := flag.NewFlagSet("state "+sub, flag.ContinueOnError)
	appPath := fs.String("app", "release.json", "")
	localPath := fs.String("local", "", "")
	apply := fs.Bool("apply", false, "")
	fs.Usage = func() { fmt.Fprint(fs.Output(), opsUsage) }
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	r, err := newRunner(*appPath, *localPath, "", out)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if sub == "verify" {
		probs, err := r.Verify(ctx)
		if err != nil {
			return err
		}
		if len(probs) > 0 {
			return fmt.Errorf("state verification failed:\n  - %s", strings.Join(probs, "\n  - "))
		}
		_, err = fmt.Fprintln(out, "state ok")
		return err
	}
	acts, err := r.Prune(ctx, *apply)
	verb := "would remove"
	if *apply {
		verb = "removed"
	}
	for _, a := range acts {
		fmt.Fprintf(out, "%s %s (%s): %s\n", verb, a.Path, a.Version, a.Reason)
	}
	if err == nil && len(acts) == 0 {
		fmt.Fprintln(out, "nothing to prune")
	}
	return err
}

func deployCmd(args []string, out io.Writer) error {
	var ver string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		ver, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	appPath := fs.String("app", "release.json", "")
	localPath := fs.String("local", "", "")
	taskExe := fs.String("task-exe", "", "")
	fs.Usage = func() { fmt.Fprint(fs.Output(), opsUsage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	r, err := newRunner(*appPath, *localPath, *taskExe, out)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	m, err := r.Deploy(ctx, ver)
	if err == nil {
		fmt.Fprintf(out, "%s %s deployed\n", m.App, m.Version)
	}
	return err
}
