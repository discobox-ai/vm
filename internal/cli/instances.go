package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/vm/internal/units"
	"github.com/discobox-ai/vm/internal/version"
	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
)

type createFlags struct {
	from, memory string
	// fromSet is whether --from was given, so an empty one, such as an
	// unset variable in --from "$VM", is refused rather than read as a
	// fresh VM.
	fromSet  func() bool
	cpus     int
	bare     bool
	urls     []string
	networks []string
	egress   []string
	closeDNS bool
}

func (f *createFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.from, "from", "", "a committed VM to copy, on a driver that commits (default: a fresh VM of the driver's base, $DISCO_VM_BASE)")
	f.fromSet = func() bool { return cmd.Flags().Changed("from") }
	cmd.Flags().IntVar(&f.cpus, "cpus", 0, "vCPUs (default: the driver's)")
	cmd.Flags().StringVar(&f.memory, "memory", "", "memory, e.g. 8GiB (default: the driver's)")
	cmd.Flags().BoolVar(&f.bare, "bare", false, "make a machine that holds nothing of the provider's account (boxd strips the in-VM CLI and token, git credentials, integrations, and default-network peers, for good; archil's machines hold none of it already)")
	cmd.Flags().StringArrayVar(&f.urls, "url", nil, "ask for one of the service's URLs, SCOPE=on|off[,strict], SCOPE ingress (where you reach it) or pool (where its peers do) (repeatable; default: the driver's); strict refuses a VM the driver cannot give that, e.g. ingress=off,strict for none but its peers' URL")
	cmd.Flags().StringSliceVar(&f.networks, "network", nil, "a provider network the machine peers on, in place of its default one (repeatable)")
	// An array, not a slice: a slice reads --egress="" as no entries at all,
	// which would fence the machine to nothing rather than be refused.
	cmd.Flags().StringArrayVar(&f.egress, "egress", nil, "fence the machine's egress to hosts, *.domains, IPv4 addresses, or ranges beyond its networks, comma-separated (repeatable); none alone is nothing beyond them")
	cmd.Flags().BoolVar(&f.closeDNS, "close-dns", false, "with --egress, let no resolver answer the machine beyond its networks; it still reaches the hosts --egress names")
}

// fence is the egress the flags ask for: nil when none is given, nothing
// beyond the networks for "none" alone. An empty entry is refused, so an
// unset variable in --egress "$HOSTS" never fences a machine to nothing.
func (f *createFlags) fence() (*machine.Egress, error) {
	if f.egress == nil {
		if f.closeDNS {
			return nil, errors.New("--close-dns needs --egress")
		}
		return nil, nil
	}
	var allow []string
	for _, value := range f.egress {
		allow = append(allow, strings.Split(value, ",")...)
	}
	switch {
	case slices.Contains(allow, ""):
		return nil, errors.New("--egress takes no empty entry")
	case slices.Equal(allow, []string{"none"}):
		// Nothing beyond the networks closes DNS already.
		return &machine.Egress{CloseDNS: f.closeDNS}, nil
	case slices.Contains(allow, "none"):
		return nil, errors.New("--egress none fences the machine to its networks alone, and takes no other entry")
	}
	return &machine.Egress{Allow: allow, CloseDNS: f.closeDNS}, nil
}

// create makes the VM name, or one of a random name when name is empty,
// started with start where it is not nil.
func (f *createFlags) create(ctx context.Context, e *engine.Engine, name string, start *engine.StartOptions) (engine.Instance, error) {
	if f.from == "" && f.fromSet() {
		return engine.Instance{}, errors.New("--from takes a committed VM's name; leave it out for a fresh VM")
	}
	memory, err := units.ParseBytes(f.memory)
	if err != nil {
		return engine.Instance{}, err
	}
	egress, err := f.fence()
	if err != nil {
		return engine.Instance{}, err
	}
	urls, err := parseURLRequests(f.urls)
	if err != nil {
		return engine.Instance{}, err
	}
	return e.Create(ctx, engine.CreateOptions{
		Name: name, From: f.from, CPUs: f.cpus, Memory: memory, Bare: f.bare, Networks: f.networks, URLs: urls, Egress: egress,
		Start: start,
	})
}

func createCommand(g *globals) *cobra.Command {
	var flags createFlags
	cmd := &cobra.Command{
		Use:   "create [NAME] [--from VM]",
		Short: "Create a VM, fresh or from a committed one, without starting it",
		Long: `Create the VM NAME (a random name when it is not given) without starting
it: a copy of the committed VM --from, or a fresh VM of the driver's base,
which is the driver's configuration ($DISCO_VM_BASE), never the create's.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			inst, err := flags.create(cmd.Context(), e, firstArg(args), nil)
			if err != nil {
				return err
			}
			fmt.Println(inst.Name)
			return nil
		},
	}
	flags.register(cmd)
	return cmd
}

func runCommand(g *globals) *cobra.Command {
	var (
		flags   createFlags
		gui     bool
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "run [NAME] [--from VM] [flags]",
		Short: "Create a VM, fresh or from a committed one, and start it",
		Long: `Create the VM NAME (a random name when it is not given) running: a copy of
the committed VM --from, or a fresh VM of the driver's base. A VM that does
not start is removed, so run leaves a running VM or none.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			inst, err := flags.create(ctx, e, firstArg(args), &engine.StartOptions{Timeout: timeout, GUI: gui})
			if err != nil {
				return err
			}
			fmt.Println(inst.Name)
			return nil
		},
	}
	flags.register(cmd)
	cmd.Flags().BoolVar(&gui, "gui", false, "show the guest's display in a native window")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long to create the VM and wait for its guest agent")
	return cmd
}

func startCommand(g *globals) *cobra.Command {
	var timeout time.Duration
	var gui bool
	cmd := &cobra.Command{
		Use:   "start INSTANCE...",
		Short: "Start instances",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return eachInstance(cmd.Context(), g, args, func(e *engine.Engine, inst engine.Instance) error {
				return e.Start(cmd.Context(), inst, engine.StartOptions{Timeout: timeout, GUI: gui})
			})
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long to wait for the guest agent")
	cmd.Flags().BoolVar(&gui, "gui", false, "show the guest's display in a native window")
	return cmd
}

func stopCommand(g *globals) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "stop INSTANCE...",
		Short: "Shut instances down in order, forcing them off after a timeout",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return eachInstance(cmd.Context(), g, args, func(e *engine.Engine, inst engine.Instance) error {
				return e.Stop(cmd.Context(), inst, timeout)
			})
		},
	}
	cmd.Flags().DurationVarP(&timeout, "time", "t", time.Minute, "how long to wait before forcing the guest off")
	return cmd
}

func pauseCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "pause INSTANCE...",
		Short: "Pause running instances whole, keeping their memory; start resumes them",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return eachInstance(cmd.Context(), g, args, func(e *engine.Engine, inst engine.Instance) error {
				return e.Pause(cmd.Context(), inst)
			})
		},
	}
}

func rmCommand(g *globals) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "rm INSTANCE...",
		Short: "Remove instances",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return eachInstance(cmd.Context(), g, args, func(e *engine.Engine, inst engine.Instance) error {
				return e.Remove(cmd.Context(), inst, force)
			})
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "stop a running instance first")
	return cmd
}

// firstArg is args' first, or empty.
func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func eachInstance(ctx context.Context, g *globals, refs []string, fn func(*engine.Engine, engine.Instance) error) error {
	e, err := g.engine()
	if err != nil {
		return err
	}
	var errs []error
	for _, ref := range refs {
		inst, err := e.Get(ctx, ref)
		if err == nil {
			err = fn(e, inst)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ref, err))
			continue
		}
		fmt.Println(inst.Name)
	}
	return errors.Join(errs...)
}

func lsCommand(g *globals) *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"ps"},
		Short:   "List VMs: running ones, and with -a stopped and committed ones, and installs that were interrupted",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			instances, err := e.List(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tFROM\tOS\tRELEASE\tSTATE\tCREATED")
			for _, inst := range instances {
				state := e.State(cmd.Context(), inst)
				if state == engine.Stopped && !all {
					continue
				}
				release := ""
				if inst.Release != nil {
					release = inst.Release.String()
				}
				release = dash(release)
				shown := string(state)
				if inst.Interrupted {
					shown = "interrupted install"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", short(inst.ID), inst.Name, dash(inst.From), inst.GuestOS, release, shown, ago(inst.Created))
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "include stopped VMs, committed ones among them, and interrupted installs, which rm removes")
	return cmd
}

func guiCommand(g *globals) *cobra.Command {
	var install bool
	cmd := &cobra.Command{
		Use:   "gui INSTANCE | gui --install [NAME]",
		Short: "Open a window on a running instance's desktop, or on an install's",
		Long: "Open a window on a running instance's desktop, and return once it is closed.\n" +
			"It can be opened as often as wanted, while the instance runs; closing it\n" +
			"leaves the instance running. On hcs it is the guest's own Remote Desktop,\n" +
			"signed in as the VM's user, where the guest serves one, and otherwise the\n" +
			"agent's stream of the desktop. Drivers with no display (boxd, docker) refuse it.\n\n" +
			"With --install, open one on an install running in another process: the\n" +
			"install of NAME, or the only one. On hcs it is the agent's stream, from the\n" +
			"guest's first logon until the install shuts it down; Windows Setup before\n" +
			"that has no desktop to show.",
		Args: func(cmd *cobra.Command, args []string) error {
			if install {
				return cobra.MaximumNArgs(1)(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			if install {
				name := ""
				if len(args) == 1 {
					name = args[0]
				}
				return e.GUIInstall(cmd.Context(), name, os.Stderr)
			}
			inst, err := e.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return e.GUI(cmd.Context(), inst)
		},
	}
	cmd.Flags().BoolVar(&install, "install", false, "open the window on an install in progress, from its first logon")
	return cmd
}

func dialCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "dial INSTANCE PORT",
		Short: "Connect to a guest port of a running instance, over stdin and stdout",
		Long: "Connect stdin and stdout to PORT in the guest, through the process that\n" +
			"holds the instance's machine: vsock on vz and libkrun, hvsocket on hcs.\n" +
			"PORT is the agent's (7300) or the service's (7302); any other is refused.\n" +
			"Whatever listens on the port authenticates its callers. When stdin ends,\n" +
			"the guest reads EOF (except on libkrun, which keeps the stream open) and\n" +
			"the answer is still copied out. Drivers with no socket into the guest\n" +
			"(boxd, docker) refuse it.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			port, err := strconv.ParseUint(args[1], 10, 32)
			if err != nil {
				return fmt.Errorf("port %q: %w", args[1], err)
			}
			e, err := g.engine()
			if err != nil {
				return err
			}
			inst, err := e.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			conn, err := e.Dial(cmd.Context(), inst, uint32(port))
			if err != nil {
				return err
			}
			defer conn.Close()
			go func() {
				_, _ = io.Copy(conn, os.Stdin)
				if cw, ok := conn.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
			}()
			_, err = io.Copy(os.Stdout, conn)
			return err
		},
	}
}

func urlCommand(g *globals) *cobra.Command {
	var scope string
	var credential bool
	cmd := &cobra.Command{
		Use:   "url INSTANCE",
		Short: "Print the URL of an instance's service",
		Long: "Print the URL of the instance's one service: what a program in the guest\n" +
			"serves on the address in its service file (/var/lib/disco-vm/service, or\n" +
			"C:\\ProgramData\\disco-vm\\service), which the driver picks and every start\n" +
			"writes. On archil and daytona each URL opens only with a credential the\n" +
			"driver mints when asked; each run mints a new one. --credential prints, on a\n" +
			"second line, archil's as HEADER: TOKEN, which a request carries, or for\n" +
			"daytona (in the URL): the URL holds the token and is itself the secret,\n" +
			"with or without --credential. Its expiry is on a third. Elsewhere neither\n" +
			"scope's URL needs a credential, so the service must authenticate its\n" +
			"callers.\n\n" +
			"--scope ingress (the default) prints where you, the instance's caller,\n" +
			"reach it: on boxd and archil an HTTPS URL, the same across stop and start;\n" +
			"on daytona a signed HTTPS URL that lasts an hour;\n" +
			"on docker and fake http://127.0.0.1:PORT while it runs, a new port at each\n" +
			"start; on vz, libkrun, and hcs a socket only you can open, unix:///PATH (or\n" +
			"npipe:////./pipe/NAME on Windows), while it runs, e.g.\n" +
			"curl --unix-socket PATH http://guest/.\n\n" +
			"--scope pool prints where the instance's peers, the other instances of its\n" +
			"pool, reach the service: the instance's own address on its networks, where\n" +
			"every port it listens on is reachable too (boxd on networks:\n" +
			"http://<machine>.boxd:7302; docker: the container's address), the\n" +
			"ingress URL where that is how peers reach it, or on vz, libkrun, and hcs\n" +
			"the same socket, given even with ingress off.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := machine.ParseURLScope(scope)
			if err != nil {
				return fmt.Errorf("--scope: %w", err)
			}
			e, err := g.engine()
			if err != nil {
				return err
			}
			inst, err := e.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			u, err := e.URL(cmd.Context(), inst, s)
			if err != nil {
				return err
			}
			fmt.Println(u.URL)
			if credential && u.Credential != nil {
				// A token in the URL is printed with it already; there is
				// no header to send.
				if u.Credential.InURL() {
					fmt.Printf("(in the URL)\n%s\n", expiry(u.Credential))
				} else {
					fmt.Printf("%s: %s\n%s\n", u.Credential.Header, u.Credential.Token, expiry(u.Credential))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&scope, "scope", string(machine.URLIngress), "the URL's audience: ingress (you) or pool (the instance's peers)")
	cmd.Flags().BoolVar(&credential, "credential", false, "also print the credential the URL answers, where the driver mints one, as HEADER: TOKEN (or \"(in the URL)\" where the URL holds it), then when it expires (\"never\" for a token with no expiry)")
	return cmd
}

func reachCommand(g *globals) *cobra.Command {
	var credential bool
	cmd := &cobra.Command{
		Use:   "reach INSTANCE",
		Short: "Print how a member of the pool reaches the pool's host",
		Long: "Print how INSTANCE, a member of a pool with a host (--pool-host), reaches\n" +
			"that host: a URL, or the guest port it dials to the host; then, where the\n" +
			"member resolves no names, the address to dial for the URL's host; and\n" +
			"whether something on the path terminates TLS. Where the host's front checks\n" +
			"a credential, --credential prints it as HEADER: TOKEN, then its expiry;\n" +
			"each run mints a new one.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			inst, err := e.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			r, err := e.Reach(cmd.Context(), inst)
			if err != nil {
				return err
			}
			if r.URL != "" {
				fmt.Println(r.URL)
			} else {
				fmt.Printf("guest port %d\n", r.Port)
			}
			if r.Address != "" {
				fmt.Println("address:", r.Address)
			}
			if r.TLSTerminated {
				fmt.Println("tls: terminated on the path")
			}
			if credential && r.Credential != nil {
				fmt.Printf("%s: %s\n%s\n", r.Credential.Header, r.Credential.Token, expiry(r.Credential))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&credential, "credential", false, "also print the credential the host's front checks, where it checks one, as HEADER: TOKEN, then when it expires")
	return cmd
}

func inspectCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "inspect INSTANCE",
		Short: "Show an instance, its guest when it is running, and what its driver reports of it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			inst, err := e.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			out := struct {
				engine.Instance
				State       engine.State       `json:"state"`
				Guest       *machine.GuestInfo `json:"guest,omitempty"`
				Report      *machine.Report    `json:"report,omitempty"`
				ReportError string             `json:"reportError,omitempty"`
			}{Instance: inst, State: e.State(cmd.Context(), inst)}
			if out.State == engine.Running {
				if g, err := e.Guest(cmd.Context(), inst); err == nil {
					if info, err := g.Info(cmd.Context()); err == nil {
						out.Guest = &info
					}
				}
			}
			// The report says why a guest does not answer, so it is read
			// whatever the state, and shown when it has anything to say. One
			// that could not be read is said, as a guest that does not
			// answer is left out: inspect is run when something is wrong.
			switch report, err := e.Report(cmd.Context(), inst); {
			case err != nil:
				out.ReportError = err.Error()
			case len(report.Components) > 0:
				out.Report = &report
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		},
	}
}

type execOptions struct {
	argv      []string
	env       []string
	dir, user string
	stdin     bool
}

func execCommand(g *globals) *cobra.Command {
	var opts execOptions
	cmd := &cobra.Command{
		Use:   "exec [flags] INSTANCE [--] COMMAND...",
		Short: "Run a command in a running instance",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.MinimumNArgs(2)(cmd, args); err != nil {
				return err
			}
			if len(execArgv(args)) == 0 {
				return errors.New(`exec needs a command after "--"`)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			inst, err := e.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			opts.argv = execArgv(args)
			return execIn(cmd.Context(), e, inst, opts)
		},
	}
	cmd.Flags().BoolVarP(&opts.stdin, "interactive", "i", false, "keep stdin open")
	cmd.Flags().StringArrayVarP(&opts.env, "env", "e", nil, "set an environment variable (KEY=VALUE)")
	cmd.Flags().StringVarP(&opts.dir, "workdir", "w", "", "working directory in the guest")
	cmd.Flags().StringVarP(&opts.user, "user", "u", "", "run as this guest account")
	// Everything after the instance belongs to the guest command.
	cmd.Flags().SetInterspersed(false)
	return cmd
}

// execArgv is the guest command in exec's args, which start with the
// instance. Flag parsing stops at the instance, so a "--" right after it
// reaches here unconsumed: it ends exec's flags, whether or not a "--" before
// the instance already did, and is dropped. A later "--" is the guest
// command's.
func execArgv(args []string) []string {
	argv := args[1:]
	if argv[0] == "--" {
		argv = argv[1:]
	}
	return argv
}

// execIn runs a command in an instance and turns its exit code into ours.
func execIn(ctx context.Context, e *engine.Engine, inst engine.Instance, opts execOptions) error {
	g, err := e.Guest(ctx, inst)
	if err != nil {
		return err
	}
	req := machine.ExecRequest{Argv: opts.argv, Env: opts.env, Dir: opts.dir, User: opts.user}
	var stdin io.Reader
	if opts.stdin {
		stdin = os.Stdin
	}
	defer context.AfterFunc(ctx, exitOnSecondSignal)()
	code, err := machine.Run(ctx, g, req, stdin, os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitError{code}
	}
	return nil
}

// exitOnSecondSignal waits for another interrupt once exec's first has
// canceled it, and ends disco-vm at once on it. The first leaves exec
// waiting for the guest to confirm its process killed (machine.Process.Close,
// up to a guest's 45 s), which a second cuts short, saying so. Only exec
// does this: the engine's own cleanup after a cancel is never cut short.
func exitOnSecondSignal() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	sig := <-signals
	fmt.Fprintln(os.Stderr, "disco-vm: not waiting for the guest to confirm the process killed; it may still be running")
	if sig == syscall.SIGTERM {
		os.Exit(143)
	}
	os.Exit(130)
}

func infoCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "info",
		Short: "Show the driver, its capabilities, and whether this host can run it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := g.engine()
			if err != nil {
				return err
			}
			check := "ok"
			if err := e.Driver.Check(cmd.Context()); err != nil {
				check = err.Error()
			}
			config, err := g.configInEffect(e.Driver.Name())
			if err != nil {
				return err
			}
			caps, _ := json.MarshalIndent(e.Driver.Capabilities(), "  ", "  ")
			fmt.Printf("version:  %s\nroot:     %s\npool:  %s\ndriver:   %s (available: %s)\nconfig:   %s\ncheck:    %s\ncapabilities:\n  %s\n",
				version.String(), g.dir(), e.Pool, e.Driver.Name(), strings.Join(machine.Names(), ", "), config, check, caps)
			return nil
		},
	}
}

// short is the 12-character form of an ID people read.
func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// dash is s, or "-" when it is empty.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// parseURLRequests reads --url values, SCOPE=on|off[,strict], one request
// for each scope at most.
func parseURLRequests(values []string) (machine.URLRequests, error) {
	var urls machine.URLRequests
	seen := map[machine.URLScope]bool{}
	for _, value := range values {
		name, rest, ok := strings.Cut(value, "=")
		mode, strict, _ := strings.Cut(rest, ",")
		if !ok || (mode != "on" && mode != "off") || (strict != "" && strict != "strict") {
			return urls, fmt.Errorf("--url %q: want SCOPE=on|off[,strict]", value)
		}
		scope, err := machine.ParseURLScope(name)
		if err != nil {
			return urls, fmt.Errorf("--url %q: the scope is ingress or pool", value)
		}
		req := machine.URLRequest{Mode: machine.URLMode(mode), Strict: strict == "strict"}
		if scope == machine.URLPool {
			urls.Pool = req
		} else {
			urls.Ingress = req
		}
		if seen[scope] {
			return urls, fmt.Errorf("--url: %s given twice", scope)
		}
		seen[scope] = true
	}
	return urls, nil
}

// expiry is when c expires, as RFC 3339, or "never" for a token with no
// expiry (a shared credential, machine.URLCapabilities.Shared).
func expiry(c *machine.Credential) string {
	if c.Expires.IsZero() {
		return "never"
	}
	return c.Expires.UTC().Format(time.RFC3339)
}
