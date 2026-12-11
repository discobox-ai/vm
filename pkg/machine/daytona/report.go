package daytona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// The toolbox keeps a record of every process it runs and, as asked at its
// start (keepLogs), its output: a process launched with until_cleanup keeps
// both, its exit included, until the record is deleted, its output up to
// Daytona's 8 MiB, the oldest evicted past that, and through a sandbox's
// stop and start. A process's name is an alias it holds while it runs,
// though its record keeps it, and GET /processes?name= lists the records
// of every process that had it, exited ones too; its tag never changes, and
// GET /processes lists the records of a tag in creation order, exited
// ones too (Daytona's toolbox API, read 2026-12-11, and seen on Daytona
// the same day). So systemd is launched tagged systemdTag,
// keeping its logs, and the report finds it again by its tag once systemd
// has exited, in Daytona's own namespaces, never systemd's.

// systemdTag tags every toolbox process that runs systemd (launch).
const systemdTag = systemdProcess

// reportWait bounds a report's reads of the toolbox, so a toolbox that does
// not answer holds no caller.
var reportWait = 30 * time.Second

// Report is, while the sandbox runs, a machine.ComponentGuestInit for the
// toolbox process that runs systemd (ADR 26-12-10-732): its details are
// the toolbox's record of it and the tail of its output, read by the
// toolbox's API outside systemd's namespaces, so they answer once systemd
// has exited. A stopped or paused sandbox's report is empty: its toolbox
// does not answer; and so is that of a VM whose commit was interrupted,
// whose forks are all stopped (State).
func (d *Driver) Report(ctx context.Context, inst machine.Instance) (machine.Report, error) {
	if inst.Pool != d.pool || machine.ValidateName(inst.Name) != nil {
		return machine.Report{}, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, ErrCommitInterrupted):
		return machine.Report{}, nil
	case err != nil:
		return machine.Report{}, err
	}
	// One read as starting just after a start is running.
	if sb, err = d.settled(ctx, sb); err != nil {
		return machine.Report{}, err
	}
	if sb.Status != statusRunning {
		return machine.Report{}, nil
	}
	component := d.api.systemdComponent(ctx, sb.ID, sb.ToolboxURL)
	// A caller that gave up has no report: its own cancellation is not the
	// guest's health.
	if err := ctx.Err(); err != nil {
		return machine.Report{}, err
	}
	return machine.Report{Components: []machine.Component{component}}, nil
}

// systemdComponent reads the guest-init component of sandbox sb from its
// toolbox at base, within reportWait. Of the records of systemdTag the
// newest is reported, with its output's tail: the one that runs, or, where
// none does, the last to have run. Where it runs and one before it exited
// (launchSystemd keeps the newest that exited), that one and its output
// follow in the details, so what ended it outlives the start that ran
// systemd again. They are not in the health or the summary: a stop's halt
// ends systemd too, so one ended before says nothing wrong of the one that
// runs.
//
// With no record of the tag, systemd may run as a process an earlier
// driver launched untagged: a VM started before the tag, and running
// since, whose start found it running (NAME_CONFLICT). It is found by its
// name, running: one of the name that exited may be an earlier driver's
// that a stop ended, and is not the guest's init now. It is reported as
// it is. Only where
// neither finds one does nothing run systemd.
func (a *api) systemdComponent(ctx context.Context, sb, base string) machine.Component {
	ctx, cancel := context.WithTimeout(ctx, reportWait)
	defer cancel()
	c := machine.Component{Kind: machine.ComponentGuestInit, Name: systemdProcess}
	records, process := a.processRecords(ctx, sb, base, url.Values{"tag": {systemdTag}})
	if process.Error == "" && len(records) == 0 {
		records, process = a.processRecords(ctx, sb, base, url.Values{"name": {systemdProcess}, "state": {"running"}})
	}
	switch {
	case process.Error != "":
		c.Health, c.Summary = machine.HealthUnknown, "Daytona's toolbox's processes could not be read: "+process.Error
		c.Details = []machine.Detail{process}
		return c
	case len(records) == 0:
		c.Health, c.Summary = machine.HealthDown, "Daytona's toolbox has no process of systemd, so nothing runs it"
		c.Details = []machine.Detail{process}
		return c
	}
	last := records[len(records)-1]
	process.Text = string(tail(last.raw))
	if !json.Valid([]byte(process.Text)) {
		process.MediaType = "text/plain"
	}
	c.Health, c.Summary = systemdHealth(last.processInfo)
	c.Details = []machine.Detail{process, a.processOutput(ctx, sb, base, last.processInfo, "logs")}
	if last.State == "terminal" || len(records) < 2 {
		return c
	}
	prev := records[len(records)-2]
	if prev.State != "terminal" {
		return c
	}
	previous := machine.Detail{Name: "previous-process", Source: process.Source, MediaType: "application/json", Text: string(tail(prev.raw))}
	if !json.Valid([]byte(previous.Text)) {
		previous.MediaType = "text/plain"
	}
	c.Details = append(c.Details, previous, a.processOutput(ctx, sb, base, prev.processInfo, "previous-logs"))
	return c
}

// processRecord is a process record as the toolbox answered it, and what
// the report reads of it.
type processRecord struct {
	raw json.RawMessage
	processInfo
}

// processRecords lists the sandbox's process records that query matches,
// in creation order, and the detail that says where from: its Error where
// they could not be read.
func (a *api) processRecords(ctx context.Context, sb, base string, query url.Values) ([]processRecord, machine.Detail) {
	detail := machine.Detail{Name: "process", Source: "GET /processes?" + query.Encode(), MediaType: "application/json"}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := a.toolboxJSON(ctx, sb, base, http.MethodGet, "/processes", query, nil, &list); err != nil {
		detail.MediaType, detail.Error = "", err.Error()
		return nil, detail
	}
	records := make([]processRecord, 0, len(list.Items))
	for _, raw := range list.Items {
		r := processRecord{raw: raw}
		if err := json.Unmarshal(raw, &r.processInfo); err != nil || r.ID == "" {
			detail.MediaType, detail.Text = "text/plain", string(tail(raw))
			detail.Error = "the toolbox answered a process record with no id"
			return nil, detail
		}
		records = append(records, r)
	}
	detail.Text = "[]"
	return records, detail
}

// systemdHealth reads the health of systemd's toolbox process from its
// record: running ok, starting or provisioning degraded, terminal down.
func systemdHealth(rec processInfo) (machine.Health, string) {
	summary := "systemd's toolbox process " + rec.ID + " is " + rec.State
	switch rec.State {
	case "running":
		return machine.HealthOK, summary
	case "starting", "provisioning":
		return machine.HealthDegraded, summary
	case "terminal":
	default:
		return machine.HealthUnknown, summary
	}
	summary = "systemd's toolbox process " + rec.ID + " ended"
	if rec.Reason != "" {
		summary += ", " + rec.Reason
	}
	if rec.ExitCode != nil {
		summary += ", exit " + strconv.Itoa(*rec.ExitCode)
	}
	if rec.Signal != "" {
		summary += ", by " + rec.Signal
	}
	return machine.HealthDown, summary
}

// logPageLimit is the most frames a page of a process's output is asked
// for: Daytona's most (default 1000, at most 5000, its documents read
// 2026-12-11), so an 8 MiB log takes few calls.
const logPageLimit = 5000

// evictionRetries is how many times a read of a process's output starts
// again after the head it asked for was evicted under it.
const evictionRetries = 3

// processOutput reads the output the toolbox kept of rec, stdout and
// stderr as it recorded them, as the detail name, and keeps its last
// machine.ReportDetailLimit bytes. The toolbox pages a log forward alone,
// so it is read from its first frame to its last. Daytona refuses a read
// from a cursor its retention evicted (CURSOR_EXPIRED), so a log whose head
// was evicted is read from after its first surviving frame, which the
// record names, that frame skipped: a read is from strictly after a
// cursor, and nothing names the one before it. One evicted under the read,
// as a process that writes fast is, starts again so from a fresh record,
// what was read before the gap dropped, since everything after it is
// newer. The frame skipped is 8 MiB from the tail kept.
func (a *api) processOutput(ctx context.Context, sb, base string, rec processInfo, name string) machine.Detail {
	path := "/processes/" + url.PathEscape(rec.ID)
	detail := machine.Detail{Name: name, Source: "GET " + path + "/logs", MediaType: "text/plain"}
	cursor := ""
	if rec.TruncatedHead {
		cursor = rec.FirstAvailableCursor
	}
	var kept []byte
	for evicted := 0; ; {
		var page struct {
			EOF    bool `json:"eof"`
			Frames []struct {
				Data string `json:"data"`
			} `json:"frames"`
			NextCursor string `json:"nextCursor"`
		}
		query := url.Values{"encoding": {"text"}, "limit": {strconv.Itoa(logPageLimit)}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		err := a.toolboxJSON(ctx, sb, base, http.MethodGet, path+"/logs", query, nil, &page)
		if _, code := statusOf(err); code == "CURSOR_EXPIRED" && evicted < evictionRetries {
			evicted++
			var fresh processInfo
			if err := a.toolboxJSON(ctx, sb, base, http.MethodGet, path, nil, nil, &fresh); err != nil {
				detail.Error = err.Error()
				break
			}
			kept, cursor = nil, fresh.FirstAvailableCursor
			continue
		}
		if err != nil {
			detail.Error = err.Error()
			break
		}
		for _, f := range page.Frames {
			kept = append(kept, f.Data...)
		}
		// Only the tail is kept while the rest is read, so a long log
		// costs no more memory than a short one: a byte past the bound,
		// so tail still sees it was cut.
		if len(kept) > 2*machine.ReportDetailLimit {
			kept = append([]byte(nil), kept[len(kept)-machine.ReportDetailLimit-1:]...)
		}
		if page.EOF || len(page.Frames) == 0 || page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	detail.Text = string(tail(kept))
	return detail
}

// tail is b's last machine.ReportDetailLimit bytes: b cut there starts
// after its first newline, so every line it has is whole, and is valid
// UTF-8.
func tail(b []byte) []byte {
	if len(b) <= machine.ReportDetailLimit {
		return b
	}
	b = b[len(b)-machine.ReportDetailLimit:]
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return bytes.ToValidUTF8(b, nil)
}
