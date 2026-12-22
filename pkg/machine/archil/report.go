package archil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// supervisorWait bounds each of the supervisor's commands a report runs, so
// a supervisor that does not answer holds no caller.
var supervisorWait = 30 * time.Second

// supervisorLines is how many lines of events and logs a report asks for;
// machine.ReportDetailLimit bounds their bytes.
const supervisorLines = "1000"

// supervisorDetails are the details of the guest-init component: the
// subcommand of Archil's client each is read with, for systemdService, its
// options, and how its text renders. events and logs print their last 20
// lines unless asked for more, and follow only with -f (seen on Archil,
// 2026-12-09).
var supervisorDetails = [...]struct {
	name, sub string
	options   []string
	mediaType string
}{
	{"state", "get", nil, "application/json"},
	{"events", "events", []string{"--lines", supervisorLines}, "application/x-ndjson"},
	{"logs", "logs", []string{"--lines", supervisorLines}, "text/plain"},
}

// Report is, while the sandbox runs, a machine.ComponentGuestInit for
// systemdService, the service of Archil's supervisor that runs systemd (ADR
// 26-11-20-447, ADR 26-12-10-732 §4): its details are the supervisor's
// state, events, and logs of it, each read with supervisorScript through the
// process API in Archil's own namespaces, as ensureSystemd and halt are,
// never entering systemd's, so they answer once systemd has exited. They
// are read at once, each within supervisorWait. A stopped or paused
// sandbox's report is empty: the supervisor runs only in a running guest.
func (d *Driver) Report(ctx context.Context, inst machine.Instance) (machine.Report, error) {
	if inst.Pool != d.pool || machine.ValidateName(inst.Name) != nil {
		return machine.Report{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case isNotFound(err):
		return machine.Report{}, fmt.Errorf("archil: VM %s: %w", inst.Name, machine.ErrNotFound)
	case err != nil:
		return machine.Report{}, err
	case sb.Status != "running":
		return machine.Report{}, nil
	}
	details := make([]machine.Detail, len(supervisorDetails))
	codes := make([]int, len(supervisorDetails))
	var wg sync.WaitGroup
	for i, s := range supervisorDetails {
		wg.Go(func() {
			details[i], codes[i] = d.api.supervisor(ctx, sb.ID, s.sub, s.options...)
			details[i].Name, details[i].MediaType = s.name, s.mediaType
		})
	}
	wg.Wait()
	// A caller that gave up has no report: its own cancellation is not the
	// guest's health.
	if err := ctx.Err(); err != nil {
		return machine.Report{}, err
	}
	// A detail is of its structured type only as the supervisor answers a
	// service it has, all of it that type: its words for one it lacks, or
	// a stderr after it, are text.
	for i, detail := range details {
		if detail.MediaType != "text/plain" && (codes[i] != 0 || !isJSON(detail.Text, detail.MediaType == "application/x-ndjson")) {
			details[i].MediaType = "text/plain"
		}
	}
	component := machine.Component{Kind: machine.ComponentGuestInit, Name: systemdService, Details: details}
	component.Health, component.Reason, component.Summary = guestInitHealth(details[0], codes[0])
	return machine.Report{Components: []machine.Component{component}}, nil
}

// isJSON says whether text is one JSON value, or, for lines, a JSON value
// on each of its lines.
func isJSON(text string, lines bool) bool {
	if !lines {
		return json.Valid([]byte(text))
	}
	for line := range strings.Lines(text) {
		if !json.Valid([]byte(line)) {
			return false
		}
	}
	return true
}

// serviceMissing says whether state, what `services get` answered with exit
// code code, is Archil's supervisor saying it has no such service. Archil's
// client also exits 1 when it cannot reach the supervisor ("connect
// management socket: ..."), which says nothing of the service, so the code
// alone does not tell (both seen on Archil, 2026-12-22).
func serviceMissing(state machine.Detail, code int) bool {
	return code == 1 && strings.Contains(state.Text, "service not found")
}

// guestInitHealth reads the health of systemdService from the supervisor's
// state (`services get`, exit code code): its JSON's state.status, active
// ok, activating degraded, any other down, as Archil answers (seen
// 2026-12-09); a service the supervisor does not have (serviceMissing) down,
// with the reason machine.ReasonInitMissing; and a state that could not be
// read unknown.
func guestInitHealth(state machine.Detail, code int) (machine.Health, machine.Reason, string) {
	switch {
	case serviceMissing(state, code):
		return machine.HealthDown, machine.ReasonInitMissing, "Archil's supervisor has no service " + systemdService + ", so nothing runs systemd"
	case state.Error != "":
		return machine.HealthUnknown, "", "Archil's supervisor's state of " + systemdService + " could not be read: " + state.Error
	}
	var got struct {
		Enabled *bool `json:"enabled"`
		State   struct {
			Status       string `json:"status"`
			RestartCount int    `json:"restart_count"`
		} `json:"state"`
	}
	if err := json.Unmarshal([]byte(state.Text), &got); err != nil || got.State.Status == "" {
		return machine.HealthUnknown, "", "Archil's supervisor's state of " + systemdService + " has no status"
	}
	summary := "systemd's service is " + got.State.Status
	if got.Enabled != nil && !*got.Enabled {
		summary += ", disabled"
	}
	if got.State.RestartCount > 0 {
		summary += ", restarted " + strconv.Itoa(got.State.RestartCount) + map[bool]string{true: " time", false: " times"}[got.State.RestartCount == 1]
	}
	switch got.State.Status {
	case "active":
		return machine.HealthOK, "", summary
	case "activating":
		return machine.HealthDegraded, "", summary
	default:
		return machine.HealthDown, "", summary
	}
}

// supervisor runs `archil-client services sub [options] systemdService` in
// the sandbox's guest with supervisorScript, within supervisorWait, and
// returns it as a detail with its exit code: one that exits nonzero, or
// could not be run, says so in its Error.
func (a *api) supervisor(ctx context.Context, id, sub string, options ...string) (machine.Detail, int) {
	words := append(append([]string{archilClient, "services", sub}, options...), systemdService)
	detail := machine.Detail{Source: strings.Join(words, " ")}
	ctx, cancel := context.WithTimeout(ctx, supervisorWait)
	defer cancel()
	line := "exec " + quoteAll(append([]string{"sh", "-c", supervisorScript, "sh", archilClient, sub, systemdService, strconv.Itoa(machine.ReportDetailLimit)}, options...))
	var code int
	var stdout, stderr []byte
	// The supervisor's get, events, and logs only read, so a lost
	// connection runs them again.
	err := rerunLost(ctx, func() (err error) {
		code, stdout, stderr, err = a.run(ctx, id, line, "/", nil)
		return err
	})
	if err != nil {
		detail.Error = err.Error()
		return detail, -1
	}
	// The script's own stderr (a guest with no tail, say) follows what it
	// kept, and the whole is bounded again here. Text that reaches the
	// bound was cut, maybe within a line or a character: it starts after
	// its first newline, so every line it has is whole (an event a JSON
	// object) and it is valid UTF-8.
	all := append(stdout, stderr...)
	if len(all) >= machine.ReportDetailLimit {
		all = all[len(all)-machine.ReportDetailLimit:]
		if i := bytes.IndexByte(all, '\n'); i >= 0 {
			all = all[i+1:]
		}
		all = bytes.ToValidUTF8(all, nil)
	}
	detail.Text = string(all)
	if code != 0 {
		detail.Error = fmt.Sprintf("exit %d", code)
	}
	return detail, code
}
