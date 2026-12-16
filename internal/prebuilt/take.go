package prebuilt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// What a target may do, from the Taskfile's PREBUILT (ADR 26-12-15-101 §5).
const (
	// ModeBuild, PREBUILT unset, builds from source: a developer's
	// machine, a release, and the weekly run.
	ModeBuild = ""
	// ModeLookup looks the key up, pulls it when present, and builds from
	// source when it is absent or the registry keeps failing: CI's libkrun
	// job.
	ModeLookup = "lookup"
	// ModePlan does what the publishing workflow's Boot job decided, with
	// no lookup of its own: a pull that fails fails.
	ModePlan = "plan"
)

// A plan's outcomes for one artifact.
const (
	OutcomePull  = "pull"
	OutcomeBuild = "build"
)

// Plan is what Boot decided for each artifact.
type Plan struct {
	Steps []Step `json:"steps"`
}

// Step is one artifact's key and outcome.
type Step struct {
	Artifact string `json:"artifact"`
	Key      string `json:"key"`
	Outcome  string `json:"outcome"`
}

// Step returns the plan's step for an artifact.
func (p Plan) Step(name string) (Step, bool) {
	for _, s := range p.Steps {
		if s.Artifact == name {
			return s, true
		}
	}
	return Step{}, false
}

// Builds is the names of the artifacts the plan builds.
func (p Plan) Builds() []string {
	var names []string
	for _, s := range p.Steps {
		if s.Outcome == OutcomeBuild {
			names = append(names, s.Artifact)
		}
	}
	return names
}

// MakePlan looks up each artifact's key once, with reg's credential, and
// plans a pull for each present and a build for each absent; buildAll plans
// a build for every one, looking nothing up. A lookup error fails it, so an
// error is never read as absent.
func MakePlan(ctx context.Context, reg *Registry, artifacts []Artifact, buildAll bool) (Plan, error) {
	var p Plan
	for _, a := range artifacts {
		key, err := a.Key(BuildPlatform())
		if err != nil {
			return p, err
		}
		outcome := OutcomeBuild
		if !buildAll {
			present, err := reg.Lookup(ctx, a, key)
			if err != nil {
				return p, err
			}
			if present {
				outcome = OutcomePull
			}
		}
		p.Steps = append(p.Steps, Step{Artifact: a.Name, Key: key, Outcome: outcome})
	}
	return p, nil
}

// WritePlan writes p to path.
func WritePlan(path string, p Plan) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644) //nolint:gosec // G306: a build output
}

// ReadPlan reads the plan at path.
func ReadPlan(path string) (Plan, error) {
	var p Plan
	data, err := os.ReadFile(path) //nolint:gosec // G304: the plan the Taskfile names
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Take empties the artifact's directory and fills it with the prebuilt of
// its key, when mode allows it and there is one. It returns true when the
// caller must build from source, then call Built. It logs the key and what
// it did.
func Take(ctx context.Context, reg *Registry, a Artifact, mode string, plan *Plan, log io.Writer) (bool, error) {
	key, err := a.Key(BuildPlatform())
	if err != nil {
		return false, err
	}
	if err := Empty(a.Dir); err != nil {
		return false, err
	}
	building := func(why string) (bool, error) {
		fmt.Fprintf(log, "prebuilt: %s %s: building from source: %s\n", a.Name, key, why)
		return true, Empty(a.Dir)
	}
	pull := func() (string, error) {
		var digest string
		err := reg.Retry(ctx, "pulling "+a.Tag(key), func() error {
			var err error
			digest, err = reg.Pull(ctx, a, key)
			return err
		})
		return digest, err
	}
	switch mode {
	case ModeBuild:
		return building("pulling is off (PREBUILT is unset)")
	case ModeLookup:
		var present bool
		err := reg.Retry(ctx, "looking up "+a.Tag(key), func() error {
			var err error
			present, err = reg.Lookup(ctx, a, key)
			return err
		})
		switch {
		case err != nil:
			return building(fmt.Sprintf("the lookup kept failing: %v", err))
		case !present:
			return building("no prebuilt of this key")
		}
		digest, err := pull()
		if err != nil {
			return building(fmt.Sprintf("the pull kept failing: %v", err))
		}
		return false, pulled(a, key, digest, log)
	case ModePlan:
		if plan == nil {
			return false, errors.New("PREBUILT=plan needs a plan")
		}
		step, ok := plan.Step(a.Name)
		if !ok {
			return false, fmt.Errorf("%s: the plan has no step for it", a.Name)
		}
		if step.Key != key {
			return false, fmt.Errorf("%s: the plan is for key %s, and the checkout's is %s", a.Name, step.Key, key)
		}
		switch step.Outcome {
		case OutcomeBuild:
			return building("the plan builds it")
		case OutcomePull:
			digest, err := pull()
			if err != nil {
				return false, fmt.Errorf("%s: the plan pulls it: %w", a.Name, err)
			}
			return false, pulled(a, key, digest, log)
		default:
			return false, fmt.Errorf("%s: the plan's outcome %q is neither %s nor %s", a.Name, step.Outcome, OutcomePull, OutcomeBuild)
		}
	default:
		return false, fmt.Errorf("PREBUILT=%q is not %q, %q, or unset", mode, ModeLookup, ModePlan)
	}
}

func pulled(a Artifact, key, digest string, log io.Writer) error {
	if err := WriteRecord(a.Dir, Record{Artifact: a.Name, Key: key, How: HowPulled, Digest: digest}); err != nil {
		return err
	}
	fmt.Fprintf(log, "prebuilt: %s %s: pulled %s\n", a.Name, key, digest)
	return nil
}

// Built records that the artifact's directory holds its build from source,
// of the current key. A directory with no files is refused.
func Built(a Artifact, log io.Writer) error {
	key, err := a.Key(BuildPlatform())
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(a.Dir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("%s: %s is empty", a.Name, a.Dir)
	}
	if err := WriteRecord(a.Dir, Record{Artifact: a.Name, Key: key, How: HowBuilt}); err != nil {
		return err
	}
	fmt.Fprintf(log, "prebuilt: %s %s: built from source\n", a.Name, key)
	return nil
}

// Stage writes, into out, the plan and a layer of each artifact it builds,
// which must be built from source and of the planned key: what Boot booted,
// for Push to push.
func Stage(p Plan, artifacts []Artifact, out string) error {
	if err := Empty(out); err != nil {
		return err
	}
	for _, step := range p.Steps {
		if step.Outcome != OutcomeBuild {
			continue
		}
		a, err := find(artifacts, step.Artifact)
		if err != nil {
			return err
		}
		r, err := CheckCurrent(a, step.Key)
		if err != nil {
			return err
		}
		if r.How != HowBuilt {
			return fmt.Errorf("%s: the plan builds it, and %s holds one %s", a.Name, a.Dir, r.How)
		}
		if err := writeTarFile(a.Dir, filepath.Join(out, a.Name+".tar")); err != nil {
			return err
		}
	}
	return WritePlan(filepath.Join(out, "plan.json"), p)
}

func writeTarFile(dir, path string) error {
	f, err := os.Create(path) //nolint:gosec // G304: the stage directory's
	if err != nil {
		return err
	}
	return errors.Join(WriteTar(dir, f), f.Close())
}

// PushStaged pushes each layer Stage wrote into in whose tag is absent,
// after checking its key is still the checkout's. It runs no build.
func PushStaged(ctx context.Context, reg *Registry, artifacts []Artifact, in string, log io.Writer) error {
	p, err := ReadPlan(filepath.Join(in, "plan.json"))
	if err != nil {
		return err
	}
	builds := p.Builds()
	if len(builds) == 0 {
		fmt.Fprintln(log, "prebuilt: the plan builds nothing, so there is nothing to push")
		return nil
	}
	for _, name := range builds {
		step, _ := p.Step(name)
		a, err := find(artifacts, name)
		if err != nil {
			return err
		}
		key, err := a.Key(BuildPlatform())
		if err != nil {
			return err
		}
		if key != step.Key {
			return fmt.Errorf("%s: Boot booted key %s, and the checkout's is %s", name, step.Key, key)
		}
		pushed, digest, err := reg.Push(ctx, a, key, filepath.Join(in, name+".tar"))
		switch {
		case err != nil:
			return err
		case pushed:
			fmt.Fprintf(log, "prebuilt: pushed %s:%s as %s\n", reg.repository(), a.Tag(key), digest)
		default:
			fmt.Fprintf(log, "prebuilt: %s:%s is there already; it is never overwritten\n", reg.repository(), a.Tag(key))
		}
	}
	return nil
}

func find(artifacts []Artifact, name string) (Artifact, error) {
	for _, a := range artifacts {
		if a.Name == name {
			return a, nil
		}
	}
	names := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		names = append(names, a.Name)
	}
	return Artifact{}, fmt.Errorf("%s is none of the artifacts given (%s)", name, strings.Join(names, ", "))
}
