// Command disco-vm-prebuilt is CI's reuse of the krun kernel and the libkrun
// runtime by the hash of their inputs (ADR 26-12-15-101), run by the
// Taskfile's build and prebuilt:* targets. Each ARTIFACT is three
// arguments: its name, the directory its build writes, and its bake target's
// JSON as the Taskfile passes it to docker buildx bake.
//
//	disco-vm-prebuilt key ARTIFACT
//	    print the artifact's key, and with -v the text it hashes
//	disco-vm-prebuilt take [-mode lookup|plan] ARTIFACT
//	    empty the artifact's directory and fill it with the prebuilt of its
//	    key when the mode says to; a directory left with no record is the
//	    caller's to build from source, then record with built
//	disco-vm-prebuilt built ARTIFACT
//	    record the directory's build from source, of the current key
//	disco-vm-prebuilt check ARTIFACT
//	    refuse a directory whose record is not the current key
//	disco-vm-prebuilt plan -auth [-all] ARTIFACT...
//	    look each key up with $GITHUB_TOKEN and write the plan (-plan): pull
//	    each present, build each absent (each one, with -all); print the
//	    names it builds
//	disco-vm-prebuilt stage -out DIR ARTIFACT...
//	    write the plan and a layer of each artifact it built into DIR
//	disco-vm-prebuilt push -auth -in DIR ARTIFACT...
//	    push each layer in DIR whose key is still the checkout's and whose
//	    tag is absent
//	disco-vm-prebuilt report
//	    open an issue in $GITHUB_REPOSITORY saying the weekly build from
//	    source failed, or comment on the one still open, naming the run
//	    ($GITHUB_TOKEN, $GITHUB_SERVER_URL, $GITHUB_RUN_ID)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/discobox-ai/vm/internal/prebuilt"
	"github.com/discobox-ai/vm/internal/release"
)

const usage = "usage: disco-vm-prebuilt key|take|built|check|plan|stage|push [flags] NAME DIR TARGET..., or report"

// reportTitle is the one issue a failing weekly run keeps to.
const reportTitle = "The weekly build of the krun kernel and runtime from source failed"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "disco-vm-prebuilt:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	mode := fs.String("mode", prebuilt.ModeBuild, "take: lookup, plan, or empty to build from source")
	planPath := fs.String("plan", "build/prebuilt.plan.json", "take -mode plan, plan: the plan")
	auth := fs.Bool("auth", false, "plan, push: sign in to the registry as $GITHUB_ACTOR with $GITHUB_TOKEN")
	all := fs.Bool("all", false, "plan: build every artifact, looking nothing up")
	out := fs.String("out", "build/prebuilt", "stage: the directory to write")
	in := fs.String("in", "build/prebuilt", "push: the directory stage wrote")
	repository := fs.String("repository", env("PREBUILT_REPOSITORY", prebuilt.Repository), "the package prebuilts are tags of ($PREBUILT_REPOSITORY, to try a registry on localhost)")
	insecure := fs.Bool("insecure", false, "reach the registry over plain http (tests)")
	verbose := fs.Bool("v", false, "key: print the text it hashes")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if cmd == "report" {
		return report(ctx)
	}
	artifacts, err := parseArtifacts(fs.Args())
	if err != nil {
		return err
	}
	reg := &prebuilt.Registry{
		Repository: *repository,
		Insecure:   *insecure,
		Attempts:   5,
		Delay:      5 * time.Second,
		Log:        os.Stderr,
	}
	if *auth {
		token, actor := os.Getenv("GITHUB_TOKEN"), os.Getenv("GITHUB_ACTOR")
		if token == "" || actor == "" {
			return errors.New("-auth needs GITHUB_TOKEN and GITHUB_ACTOR")
		}
		reg.Auth = &authn.Basic{Username: actor, Password: token}
	}

	one := func() (prebuilt.Artifact, error) {
		if len(artifacts) != 1 {
			return prebuilt.Artifact{}, fmt.Errorf("%s takes one artifact, not %d", cmd, len(artifacts))
		}
		return artifacts[0], nil
	}
	switch cmd {
	case "key":
		a, err := one()
		if err != nil {
			return err
		}
		text, err := a.KeyText(prebuilt.BuildPlatform())
		if err != nil {
			return err
		}
		key, err := a.Key(prebuilt.BuildPlatform())
		if err != nil {
			return err
		}
		if *verbose {
			fmt.Fprint(os.Stderr, text)
		}
		fmt.Println(key)
		return nil
	case "take":
		a, err := one()
		if err != nil {
			return err
		}
		var plan *prebuilt.Plan
		if *mode == prebuilt.ModePlan {
			p, err := prebuilt.ReadPlan(*planPath)
			if err != nil {
				return err
			}
			plan = &p
		}
		_, err = prebuilt.Take(ctx, reg, a, *mode, plan, os.Stderr)
		return err
	case "built":
		a, err := one()
		if err != nil {
			return err
		}
		return prebuilt.Built(a, os.Stderr)
	case "check":
		a, err := one()
		if err != nil {
			return err
		}
		key, err := a.Key(prebuilt.BuildPlatform())
		if err != nil {
			return err
		}
		_, err = prebuilt.CheckCurrent(a, key)
		return err
	case "plan":
		if !*auth && !*all {
			return errors.New("plan looks keys up authenticated: pass -auth, or -all to look nothing up")
		}
		p, err := prebuilt.MakePlan(ctx, reg, artifacts, *all)
		if err != nil {
			return err
		}
		for _, s := range p.Steps {
			fmt.Fprintf(os.Stderr, "prebuilt: %s %s: %s\n", s.Artifact, s.Key, s.Outcome)
		}
		if err := prebuilt.WritePlan(*planPath, p); err != nil {
			return err
		}
		fmt.Println(strings.Join(p.Builds(), " "))
		return nil
	case "stage":
		p, err := prebuilt.ReadPlan(*planPath)
		if err != nil {
			return err
		}
		return prebuilt.Stage(p, artifacts, *out)
	case "push":
		if !*auth {
			return errors.New("push needs -auth")
		}
		return prebuilt.PushStaged(ctx, reg, artifacts, *in, os.Stderr)
	default:
		return errors.New(usage)
	}
}

// report opens or comments on the weekly run's failure issue.
func report(ctx context.Context) error {
	repo, token, run := os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_TOKEN"), os.Getenv("GITHUB_RUN_ID")
	if repo == "" || token == "" || run == "" {
		return errors.New("report needs GITHUB_REPOSITORY, GITHUB_TOKEN, and GITHUB_RUN_ID")
	}
	runURL := env("GITHUB_SERVER_URL", "https://github.com") + "/" + repo + "/actions/runs/" + run
	gh := &release.GitHub{API: env("GITHUB_API_URL", "https://api.github.com"), Token: token, Log: os.Stderr}
	body := "The weekly run of the prebuilt workflow builds the krun kernel and the libkrun runtime from source, whatever their keys, and boots them (`go tool task test:libkrun`). It didn't succeed (it failed, timed out or was canceled): " + runURL + "\n\n" +
		"The run builds from Ubuntu's live pockets, so a kernel or runtime that no longer builds on Ubuntu's newer packages fails here first. A flaky boot fails it too: the run's log says which. Pull requests and main go on taking the prebuilts of the current keys, and the next change to a kernel or runtime input builds from source as this run did.\n"
	// GITHUB_TOKEN opens and comments as github-actions[bot].
	_, err := gh.Report(ctx, repo, "github-actions[bot]", reportTitle, body)
	return err
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// parseArtifacts reads NAME DIR TARGET triples.
func parseArtifacts(args []string) ([]prebuilt.Artifact, error) {
	if len(args) == 0 || len(args)%3 != 0 {
		return nil, fmt.Errorf("want NAME DIR TARGET for each artifact, got %d arguments", len(args))
	}
	var artifacts []prebuilt.Artifact
	for i := 0; i < len(args); i += 3 {
		a := prebuilt.Artifact{Name: args[i], Dir: args[i+1], Target: args[i+2]}
		if err := a.Check(); err != nil {
			return nil, err
		}
		artifacts = append(artifacts, a)
	}
	return artifacts, nil
}
