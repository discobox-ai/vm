package daytona

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheReportAnswersWhenSystemdIsGone: Report gives, while the sandbox
// runs, a guest-init component of the toolbox process that runs systemd,
// its details the toolbox's record of it and its output's tail, read by
// the toolbox's API outside systemd's namespaces, so they answer once
// systemd has exited and every guest operation is
// machine.ErrGuestNotRunning: its health then down, with its exit. The
// output is its last machine.ReportDetailLimit bytes from its first whole
// line. A start keeps the newest record that exited, whose record and
// output follow a running one's, and forgets the rest; a toolbox that does
// not answer is unknown within reportWait. A stopped VM's report is empty,
// and a gone one machine.ErrNotFound.
func TestTheReportAnswersWhenSystemdIsGone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "report", "")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if report, err := d.Report(ctx, inst); err != nil || len(report.Components) != 0 {
		t.Errorf("Report of a stopped VM: %+v, %v; want it empty", report, err)
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if inst, err = d.Instance(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	guestInit := func(t *testing.T) machine.Component {
		t.Helper()
		report, err := d.Report(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Components) != 1 || report.Components[0].Kind != machine.ComponentGuestInit || report.Components[0].Name != systemdProcess {
			t.Fatalf("Report: %+v; want one %s component, %s", report, machine.ComponentGuestInit, systemdProcess)
		}
		c := report.Components[0]
		if len(c.Details) == 0 || c.Details[0].Name != "process" {
			t.Fatalf("guest-init's details: %+v; want the process's record first", c.Details)
		}
		for _, d := range c.Details {
			if d.Error != "" {
				t.Fatalf("guest-init's %s from %s: %s", d.Name, d.Source, d.Error)
			}
		}
		return c
	}
	// The create ran systemd and halted it: that record is the one before.
	c := guestInit(t)
	if c.Health != machine.HealthOK || !strings.HasSuffix(c.Summary, " is running") || len(c.Details) != 4 {
		t.Fatalf("guest-init of a running VM: %+v; want ok, running, with its process and logs and the create's", c)
	}
	process, logs := c.Details[0], c.Details[1]
	if process.Source != "GET /processes?tag="+systemdTag || process.MediaType != "application/json" || !strings.Contains(process.Text, `"tag":"`+systemdTag+`"`) {
		t.Errorf("process of a running VM: %+v; want its record, tagged", process)
	}
	if logs.Name != "logs" || !strings.HasSuffix(logs.Source, "/logs") || logs.MediaType != "text/plain" || logs.Text != fakeSystemdSays {
		t.Errorf("logs of a running VM: %+v; want %q", logs, fakeSystemdSays)
	}
	if c.Details[2].Name != "previous-process" || !strings.Contains(c.Details[2].Text, `"exitCode":137`) || c.Details[3].Name != "previous-logs" {
		t.Errorf("the create's systemd: %+v; want its record, halted, and its logs", c.Details[2:])
	}

	// systemd exits, having written more than the bound, as several pages.
	var b strings.Builder
	for i := 0; b.Len() <= 10*machine.ReportDetailLimit; i++ {
		fmt.Fprintf(&b, "systemd[1]: line %d é\n", i)
	}
	said := b.String()
	all := fakeSystemdSays + said
	kept := all[len(all)-machine.ReportDetailLimit:]
	kept = kept[strings.IndexByte(kept, '\n')+1:]
	f.exitSystemd(inst.ID, 255, said)
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard); !errors.Is(err, machine.ErrGuestNotRunning) {
		t.Fatalf("exec once systemd is gone: exit %d, %v; want machine.ErrGuestNotRunning", code, err)
	}
	c = guestInit(t)
	if c.Health != machine.HealthDown || !strings.HasSuffix(c.Summary, " ended, exited, exit 255") || len(c.Details) != 2 {
		t.Fatalf("guest-init once systemd is gone: %+v; want down, exit 255, its process and logs", c)
	}
	if c.Details[1].Text != kept {
		t.Errorf("logs once systemd is gone: %d bytes; want its last %d bytes from a whole line", len(c.Details[1].Text), len(kept))
	}
	if !strings.Contains(c.Details[0].Text, `"state":"terminal"`) {
		t.Errorf("process once systemd is gone: %s; want it terminal", c.Details[0].Text)
	}

	// Its head evicted, the output is read from the first frame kept; and
	// evicted again under the read, from the first frame kept then.
	f.mu.Lock()
	var exited *fakeProc
	for _, p := range f.procs {
		if p.sandbox == inst.ID && p.tag == systemdTag && (exited == nil || p.seq > exited.seq) {
			exited = p
		}
	}
	f.mu.Unlock()
	exited.mu.Lock()
	exited.evicted, exited.evictNext = 1, 6
	exited.mu.Unlock()
	if c = guestInit(t); c.Details[1].Text != kept {
		t.Errorf("logs evicted under the read: %d bytes; want the last %d", len(c.Details[1].Text), len(kept))
	}
	exited.mu.Lock()
	if exited.refused != 1 {
		t.Errorf("%d reads refused as evicted; want 1, the one under the read", exited.refused)
	}
	exited.evicted = 0
	exited.mu.Unlock()

	// A kill and a start run systemd again: the record that exited is
	// kept, and follows the running one's, and the create's is forgotten.
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
		t.Fatalf("a killed VM: %s, %v; want stopped", state, err)
	}
	if report, err := d.Report(ctx, inst); err != nil || len(report.Components) != 0 {
		t.Errorf("Report of a stopped VM: %+v, %v; want it empty", report, err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if inst, err = d.Instance(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	c = guestInit(t)
	if c.Health != machine.HealthOK || len(c.Details) != 4 || c.Details[1].Text != fakeSystemdSays {
		t.Fatalf("guest-init after a restart: %+v; want ok, its own logs, and the one before", c)
	}
	if !strings.Contains(c.Details[2].Text, `"exitCode":255`) || c.Details[3].Text != kept {
		t.Errorf("the one before after a restart: %s, %d bytes of logs; want exit 255 and its last %d", c.Details[2].Text, len(c.Details[3].Text), len(kept))
	}
	f.mu.Lock()
	records := 0
	for _, p := range f.procs {
		if p.sandbox == inst.ID && p.tag == systemdTag {
			records++
		}
	}
	f.mu.Unlock()
	if records != 2 {
		t.Errorf("%d records of systemd's processes after a restart; want 2, the one that runs and the one before", records)
	}

	// A toolbox that does not answer is unknown within reportWait, the
	// error in the process's detail, and the report no error.
	defer func(wait time.Duration) { reportWait = wait }(reportWait)
	reportWait = 500 * time.Millisecond
	setDeaf := func(deaf bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.id == inst.ID {
				s.deaf = deaf
			}
		}
	}
	setDeaf(true)
	start := time.Now()
	report, err := d.Report(ctx, inst)
	if took := time.Since(start); took > 6*reportWait {
		t.Errorf("Report of a deaf toolbox took %s, past its bound of %s", took, reportWait)
	}
	if err != nil || len(report.Components) != 1 {
		t.Fatalf("Report of a deaf toolbox: %+v, %v; want one component", report, err)
	}
	if c := report.Components[0]; c.Health != machine.HealthUnknown || len(c.Details) != 1 || c.Details[0].Error == "" {
		t.Errorf("guest-init of a deaf toolbox: %+v; want unknown, the error in its process", c)
	}
	setDeaf(false)

	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Report(ctx, inst); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("Report of a destroyed VM: %v; want machine.ErrNotFound", err)
	}
}

// TestTheReportFindsAnUntaggedSystemd: a VM started by an earlier driver,
// running since, runs systemd as a process named but not tagged, and a
// start finds it running and leaves it. Its report finds it by its name,
// running, rather than calling it down; with none of either, down, though
// the record of the name that exited is still listed by it.
func TestTheReportFindsAnUntaggedSystemd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFakeAPI(t, t.TempDir())
	ctx := context.Background()
	d := f.driver(t, "report", "")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "dev", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	// The create's halted record is forgotten as an earlier driver's would
	// not have been kept, and the running systemd is made untagged.
	f.mu.Lock()
	for id, p := range f.procs {
		if p.sandbox == inst.ID && p.done {
			delete(f.procs, id)
		}
	}
	f.mu.Unlock()
	f.untagSystemd(inst.ID)
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	report, err := d.Report(ctx, inst)
	if err != nil || len(report.Components) != 1 {
		t.Fatalf("Report: %+v, %v", report, err)
	}
	c := report.Components[0]
	if c.Health != machine.HealthOK || len(c.Details) != 2 || c.Details[0].Source != "GET /processes?name="+systemdProcess+"&state=running" || c.Details[1].Text != fakeSystemdSays {
		t.Errorf("guest-init of an untagged systemd: %+v; want ok, found by its name, its logs", c)
	}

	f.exitSystemd(inst.ID, 1, "")
	if report, err = d.Report(ctx, inst); err != nil || len(report.Components) != 1 {
		t.Fatalf("Report: %+v, %v", report, err)
	}
	if c := report.Components[0]; c.Health != machine.HealthDown || len(c.Details) != 1 || c.Details[0].Error != "" {
		t.Errorf("guest-init with no systemd of either: %+v; want down", c)
	}
}
