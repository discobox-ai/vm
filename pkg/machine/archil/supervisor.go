package archil

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// supervisorScript runs one command of Archil's supervisor, in Archil's own
// namespaces, never systemd's, so it answers when systemd is gone: $1 is
// Archil's client, $2 its services subcommand, $3 the service, $4 the most
// of its output to keep, and the rest the subcommand's options. It writes
// the last $4 bytes of the command's stdout and stderr together, so a long
// log crosses the process API bounded, and exits the command's status (the
// pipe to tail would lose it). Its stdin is /dev/null, so no command waits
// on input.
const supervisorScript = `exec 3>&1
c=$1 s=$2 v=$3 n=$4
shift 4
r=$( { { "$c" services "$s" "$@" "$v" </dev/null 2>&1; echo "$?" >&4; } | tail -c "$n" >&3; } 4>&1 )
exit "${r:-125}"`

// supervisorWait bounds each of Supervisor's commands, so a supervisor that
// does not answer holds no caller.
var supervisorWait = 30 * time.Second

// supervisorCommands are the subcommands of Archil's client that Supervisor
// runs for systemdService, with their options: its state, its events, its
// logs. events and logs print their last 20 lines unless asked for more,
// and follow only with -f (seen on Archil, 2026-12-09).
var supervisorCommands = [...][]string{
	{"get"},
	{"events", "--lines", supervisorLines},
	{"logs", "--lines", supervisorLines},
}

// supervisorLines is how many lines of events and logs Supervisor asks for;
// machine.SupervisorOutputLimit bounds their bytes.
const supervisorLines = "1000"

// Supervisor is what Archil's supervisor in the running VM's guest says of
// systemdService, the service that runs systemd (ADR 26-11-20-447):
// `services get`, `services events`, and `services logs`, each run with
// supervisorScript through the process API in Archil's own namespaces, as
// ensureSystemd and halt are, never entering systemd's. They run at once,
// each within supervisorWait. A command the supervisor answers with a
// nonzero status is its answer, and one that could not be run is its
// SupervisorOutput's Error, so the others still answer; only when none
// could be run is it an error.
func (d *Driver) Supervisor(ctx context.Context, inst machine.Instance) (machine.SupervisorReport, error) {
	if inst.Pool != d.pool || machine.ValidateName(inst.Name) != nil {
		return machine.SupervisorReport{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case isNotFound(err):
		return machine.SupervisorReport{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrNotFound)
	case err != nil:
		return machine.SupervisorReport{}, err
	case sb.Status == "paused" || sb.Status == "pausing":
		return machine.SupervisorReport{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrPaused)
	case sb.Status != "running":
		return machine.SupervisorReport{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	report := machine.SupervisorReport{Service: systemdService}
	outs := [...]*machine.SupervisorOutput{&report.State, &report.Events, &report.Logs}
	errs := make([]error, len(supervisorCommands))
	var wg sync.WaitGroup
	for i, command := range supervisorCommands {
		wg.Go(func() {
			*outs[i], errs[i] = d.api.supervisor(ctx, sb.ID, command[0], command[1:]...)
			if errs[i] != nil {
				outs[i].Error = errs[i].Error()
			}
		})
	}
	wg.Wait()
	if slices.IndexFunc(errs, func(err error) bool { return err == nil }) < 0 {
		return machine.SupervisorReport{}, fmt.Errorf("archil: the supervisor of %s in VM %s: %w", systemdService, inst.Name, errors.Join(errs...))
	}
	return report, nil
}

// supervisor runs `archil-client services sub [options] systemdService` in
// the sandbox's guest with supervisorScript, within supervisorWait.
func (a *api) supervisor(ctx context.Context, id, sub string, options ...string) (machine.SupervisorOutput, error) {
	words := append(append([]string{archilClient, "services", sub}, options...), systemdService)
	out := machine.SupervisorOutput{Command: strings.Join(words, " ")}
	ctx, cancel := context.WithTimeout(ctx, supervisorWait)
	defer cancel()
	line := "exec " + quoteAll(append([]string{"sh", "-c", supervisorScript, "sh", archilClient, sub, systemdService, strconv.Itoa(machine.SupervisorOutputLimit)}, options...))
	code, stdout, stderr, err := a.run(ctx, id, line, "/", nil)
	if err != nil {
		return out, fmt.Errorf("%s: %w", out.Command, err)
	}
	// The script's own stderr (a guest with no tail, say) follows what it
	// kept, and the whole is bounded again here.
	all := append(stdout, stderr...)
	if len(all) > machine.SupervisorOutputLimit {
		all = all[len(all)-machine.SupervisorOutputLimit:]
	}
	out.Exit, out.Output = code, all
	return out, nil
}
