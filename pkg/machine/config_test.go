package machine_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	_ "github.com/discobox-ai/vm/pkg/machine/drivers"
)

// TestEveryDriverDecodesItsDefinition sets every field each driver in this
// build declares, as its type's zero value, which every driver reads as its
// default, and then as its Default, a required field at its placeholder in
// both; a configuration with none is refused exactly where a field is
// required. A field the definition lists and the
// driver's own Config does not decode, of another type, or whose default
// the driver refuses, fails here.
func TestEveryDriverDecodesItsDefinition(t *testing.T) {
	for _, name := range machine.Names() {
		if name == testDriver {
			continue
		}
		t.Run(name, func(t *testing.T) {
			def, err := machine.DefinitionOf(name)
			if err != nil {
				t.Fatal(err)
			}
			if def.Description == "" || def.TakesBase() && (def.Base.Description == "" || def.Base.Env != machine.BaseEnv) {
				t.Errorf("%s has no description, or its base none", name)
			}
			zero, defaults := map[string]any{}, map[string]any{}
			required := false
			for _, f := range def.ConfigFields {
				if f.Removed != "" {
					raw, err := json.Marshal(map[string]any{f.Key: false})
					if err != nil {
						t.Fatal(err)
					}
					if err := machine.Validate(name, raw); err == nil || !strings.Contains(err.Error(), f.Removed) {
						t.Errorf("%s: removed %s: %v", name, f.Key, err)
					}
					continue
				}
				if f.Label == "" || f.Description == "" {
					t.Errorf("%s: %s has no label or description", name, f.Key)
				}
				if f.Required {
					// A required field has no default, and its placeholder is a
					// value it takes.
					required = true
					if f.Default != "" || f.Placeholder == "" {
						t.Errorf("%s: %s is required, so it has a placeholder and no default", name, f.Key)
					}
					if zero[f.Key], err = f.Parse(f.Placeholder); err != nil {
						t.Errorf("%s: %s's placeholder is not a %s", name, f.Key, f.Type)
					}
					defaults[f.Key] = zero[f.Key]
					continue
				}
				zero[f.Key] = map[string]any{machine.ConfigString: "", machine.ConfigBoolean: false, machine.ConfigNumber: 0}[f.Type]
				if f.Default != "" {
					if defaults[f.Key], err = f.Parse(f.Default); err != nil {
						t.Errorf("%s: %s's default is not a %s", name, f.Key, f.Type)
					}
				}
			}
			for what, config := range map[string]map[string]any{"its zero value": zero, "its default": defaults} {
				raw, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := machine.Validate(name, raw); err != nil {
					t.Errorf("%s: every field at %s: %v", name, what, err)
				}
			}
			if err := machine.Validate(name, nil); required != (err != nil) {
				t.Errorf("%s: no configuration: %v; a required field is %v", name, err, required)
			}
		})
	}
}

// TestPrivileged holds the fields, and the bases, that name a host resource
// or where a key or a guest's data is sent (ADR 26-11-11-215 §7): a field
// added to a driver is in this list or argued out of it.
func TestPrivileged(t *testing.T) {
	want := map[string][]string{
		"archil":  {"baseUrl"},
		"boat":    {"baseUrl"},
		"boxd":    {"addr", "inMachine", "tokenUrl"},
		"daytona": {"baseUrl"},
		"docker":  {"agent", "host"},
		"fake":    {"agent"},
		"hcs":     nil,
		"libkrun": {"agent", "base", "runtime"},
		"vz":      {"agent", "base", "macosAgent"},
	}
	for _, name := range machine.Names() {
		if name == testDriver {
			continue
		}
		t.Run(name, func(t *testing.T) {
			def, err := machine.DefinitionOf(name)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			if def.TakesBase() && def.Base.Privileged {
				got = append(got, "base")
			}
			for _, f := range def.ConfigFields {
				if f.Privileged {
					got = append(got, f.Key)
				}
			}
			slices.Sort(got)
			if w, ok := want[name]; !ok || !slices.Equal(got, w) {
				t.Errorf("%s's privileged fields are %v, want %v", name, got, w)
			}
		})
	}
}

// TestBaseFormat holds the drivers whose base names an OCI image, which an
// embedder sets to one of its own (ADR 26-11-20-547): a driver whose base
// takes one is in this list or argued out of it. libkrun's and vz's base is
// a registry reference too, but to a Linux guest image's artifacts (a
// kernel, an initrd, a root), not a container image; boxd's is boxd's own
// image name; boat's names Boat's one Ubuntu; fake's a name; hcs takes none.
func TestBaseFormat(t *testing.T) {
	// Every driver is listed, "" for one that takes no base format.
	want := map[string]machine.ImageFormat{
		"archil":  machine.OCIImage,
		"boat":    "",
		"boxd":    "",
		"daytona": machine.OCIImage,
		"docker":  machine.OCIImage,
		"fake":    "",
		"hcs":     "",
		"libkrun": "",
		"vz":      "",
	}
	for _, name := range machine.Names() {
		if name == testDriver {
			continue
		}
		t.Run(name, func(t *testing.T) {
			def, err := machine.DefinitionOf(name)
			if err != nil {
				t.Fatal(err)
			}
			var got machine.ImageFormat
			if def.TakesBase() {
				got = def.Base.Format
			}
			w, ok := want[name]
			if !ok {
				t.Fatalf("%s is not in the list", name)
			}
			if got != w {
				t.Errorf("%s's base has format %q, want %q", name, got, w)
			}
		})
	}
}

func TestValidateRefusesWhatTheDriverDoesNotTake(t *testing.T) {
	for _, c := range []struct {
		driver, config, want string
	}{
		{"fake", `{"nope":1}`, `unknown field "nope" (the driver takes agent, noCommit, noPause, maxRunning, noLoopback)`},
		{"fake", `{"noCommit":"yes"}`, "noCommit: not a bool"},
		{"fake", `{"maxRunning":-1}`, "maxRunning: not a count"},
		{"fake", `{"agent":"disco-vm"}`, "agent: not an absolute path"},
		{"fake", `[]`, "configuration"},
		{"fake", `{} {}`, "not one JSON object"},
		{"docker", `{"host":"ssh://h"}`, "host: only unix:// and tcp://"},
		{"docker", `{"root":"relative"}`, "root was removed"},
		{"boxd", `{"region":"fra","addr":"no-port"}`, "addr: not HOST:PORT"},
		{"boxd", `{"region":"fra","tokenUrl":"http://example.com/t"}`, "tokenUrl: a URL the key is sent to is https"},
		{"boxd", `{}`, "region is required"},
		{"boxd", `{"region":"New York"}`, "region: not a boxd region ID"},
		{"archil", `{"region":"mars"}`, "region: not one that runs sandboxes"},
		{"archil", `{"region":"aws-us-east-1","baseUrl":"https://h/?k=v"}`, "baseUrl: a URL the key is sent to has no userinfo, query"},
		{"nope", `{}`, `no driver "nope"`},
	} {
		err := machine.Validate(c.driver, json.RawMessage(c.config))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v, want %q", c.driver, c.config, err, c.want)
		}
	}
	// New validates before it constructs.
	if _, err := machine.New("docker", machine.Config{DriverConfig: json.RawMessage(`{"host":"ssh://h"}`)}); err == nil {
		t.Error("New made a docker driver of ssh://")
	}
	// A base URL stands in for a region's control plane.
	if err := machine.Validate("archil", json.RawMessage(`{"region":"anywhere","baseUrl":"http://127.0.0.1:1"}`)); err != nil {
		t.Error(err)
	}
}

// An archil configuration made with the data disk setting opens without it,
// whichever it said (vm#326).
func TestArchilIgnoresDataDisk(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		config := json.RawMessage(`{"region":"aws-us-east-1","dataDisk":` + value + `}`)
		if err := machine.Validate("archil", config); err != nil {
			t.Errorf("%s: %v", config, err)
		}
		got, err := machine.Normalize("archil", config)
		if err != nil || string(got) != `{"region":"aws-us-east-1"}` {
			t.Errorf("%s normalized: %s, %v", config, got, err)
		}
		if _, err := machine.New("archil", machine.Config{DriverConfig: config, Keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "key-fake"})}); err != nil {
			t.Errorf("New %s: %v", config, err)
		}
	}
}

// TestNoErrorQuotesAValue gives each driver values it refuses, and finds
// none of them in the error (ADR 26-11-11-215 §4): a value may be a file a
// person pointed at by mistake, or a URL with a password in it.
func TestNoErrorQuotesAValue(t *testing.T) {
	const secret = "s3cr3tvalue"
	for _, c := range []struct{ driver, config string }{
		{"docker", `{"host":"s3cr3tvalue"}`},
		{"docker", `{"root":"s3cr3tvalue"}`},
		{"docker", `{"agent":"s3cr3tvalue"}`},
		{"archil", `{"region":"s3cr3tvalue"}`},
		{"archil", `{"baseUrl":"https://u:s3cr3tvalue@h"}`},
		{"archil", `{"baseUrl":"http://s3cr3tvalue.example"}`},
		{"boxd", `{"addr":"s3cr3tvalue"}`},
		{"boxd", `{"tokenUrl":"ftp://s3cr3tvalue"}`},
		{"fake", `{"noCommit":"s3cr3tvalue"}`},
		{"fake", `{"agent": s3cr3tvalue}`},
	} {
		err := machine.Validate(c.driver, json.RawMessage(c.config))
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s %s: %v", c.driver, c.config, err)
		}
	}
	if _, err := machine.ConfigFromValues("fake", map[string]string{"noCommit": secret}); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("a flag's value: %v", err)
	}
}

func TestCheckKeyURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://app.boxd.sh/api/v1/auth/token": true,
		"http://127.0.0.1:8080/t":               true,
		"http://[::1]:8080/t":                   true,
		"http://localhost/t":                    true,
		"http://example.com/t":                  false,
		"https://user:pass@example.com/t":       false,
		"https://example.com/t?token=x":         false,
		"https://example.com/t#x":               false,
		"ftp://example.com/t":                   false,
		"example.com":                           false,
	} {
		if err := machine.CheckKeyURL("d", "f", raw); (err == nil) != ok {
			t.Errorf("%s: %v, want ok %v", raw, err, ok)
		}
	}
}

func TestCheckFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "agent")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := machine.CheckFile(file); err != nil {
		t.Errorf("a regular file: %v", err)
	}
	for what, path := range map[string]string{"a directory": dir, "a relative path": "agent", "a missing file": filepath.Join(dir, "none")} {
		if err := machine.CheckFile(path); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
}

func TestConfigFromEnvAndValues(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://h:2375")
	t.Setenv("DISCO_VM_DOCKER_ROOT", "")
	t.Setenv("DISCO_VM_AGENT", "")
	values := machine.ConfigFromEnv("docker")
	if len(values) != 1 || values["host"] != "tcp://h:2375" {
		t.Fatalf("docker's configuration in the environment: %v", values)
	}
	raw, err := machine.ConfigFromValues("docker", values)
	if err != nil || string(raw) != `{"host":"tcp://h:2375"}` {
		t.Fatalf("%s, %v", raw, err)
	}
	if raw, err := machine.ConfigFromValues("fake", map[string]string{"noCommit": "1", "maxRunning": "2"}); err != nil || string(raw) != `{"maxRunning":2,"noCommit":true}` {
		t.Fatalf("a boolean and a number as text: %s, %v", raw, err)
	}
	if _, err := machine.ConfigFromValues("fake", map[string]string{"noCommit": "maybe"}); err == nil {
		t.Fatal("noCommit=maybe")
	}
	if _, err := machine.ConfigFromValues("fake", map[string]string{"host": "x"}); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("another driver's field: %v", err)
	}
	if raw, err := machine.ConfigFromValues("fake", nil); raw != nil || err != nil {
		t.Fatalf("no values: %s, %v", raw, err)
	}
}

// TestConfigEnvDisagrees names a variable that says otherwise than a whole
// configuration, never one that agrees with it or with a default it leaves.
func TestConfigEnvDisagrees(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://h:2375")
	t.Setenv("DISCO_VM_DOCKER_ROOT", "/var/lib/discobox")
	t.Setenv("DISCO_VM_AGENT", "")
	for config, want := range map[string][]string{
		`{"host":"tcp://h:2375"}`: {"DISCO_VM_DOCKER_ROOT"},
		`{}`:                      {"DISCO_VM_DOCKER_ROOT", "DOCKER_HOST"},
	} {
		if got := machine.ConfigEnvDisagrees("docker", json.RawMessage(config)); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", config, got, want)
		}
	}
}

func TestCanonicalConfig(t *testing.T) {
	for _, config := range []string{"", "{}", " { } "} {
		if got, err := machine.CanonicalConfig(json.RawMessage(config)); err != nil || got != "{}" {
			t.Errorf("%q: %q, %v", config, got, err)
		}
	}
	a, _ := machine.CanonicalConfig(json.RawMessage(`{"b": 1, "a": true}`))
	b, _ := machine.CanonicalConfig(json.RawMessage(`{"a":true,"b":1}`))
	if a != b {
		t.Errorf("%s and %s", a, b)
	}
}

// testDriver is TestRegistration's, which no other test reads, registered
// once however many times the test runs.
const testDriver = "configtest"

var registerTestDriver sync.Once

// TestRegistration covers what only a registration can say: a required
// field, a number, retired fields, and a malformed definition.
func TestRegistration(t *testing.T) {
	registerTestDriver.Do(func() {
		machine.Register(testDriver, machine.Registration{
			New: func(machine.Config) (machine.Driver, error) { return nil, nil },
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{
				{Key: "need", Type: machine.ConfigString, Required: true},
				{Key: "count", Type: machine.ConfigNumber},
				{Key: "endpoint", Type: machine.ConfigString, Privileged: true},
				{Key: "oldEndpoint", Type: machine.ConfigString, Privileged: true, Retired: true, ReplacedBy: "endpoint"},
				{Key: "gone", Type: machine.ConfigBoolean, Retired: true},
			}},
			Validate: func(json.RawMessage) error { return nil },
		})
	})
	for _, config := range []string{``, `{}`, `{"count":1}`} {
		if err := machine.Validate(testDriver, json.RawMessage(config)); err == nil || !strings.Contains(err.Error(), "need is required") {
			t.Errorf("%q without a required field: %v", config, err)
		}
	}
	if raw, err := machine.ConfigFromValues(testDriver, map[string]string{"need": "x", "count": "2.5"}); err != nil || string(raw) != `{"count":2.5,"need":"x"}` {
		t.Errorf("%s, %v", raw, err)
	}

	// A retired key is decoded into its replacement, or dropped, for good,
	// and refused beside its replacement; it is listed nowhere a person
	// reads.
	for config, want := range map[string]string{
		`{"need":"x","oldEndpoint":"e"}`: `{"endpoint":"e","need":"x"}`,
		`{"need":"x","gone":true}`:       `{"need":"x"}`,
	} {
		if got, err := machine.Normalize(testDriver, json.RawMessage(config)); err != nil || string(got) != want {
			t.Errorf("%s: %s, %v, want %s", config, got, err, want)
		}
	}
	if _, err := machine.Normalize(testDriver, json.RawMessage(`{"need":"x","endpoint":"a","oldEndpoint":"b"}`)); err == nil || !strings.Contains(err.Error(), "both are given") {
		t.Errorf("a retired key beside its replacement: %v", err)
	}
	if def, _ := machine.DefinitionOf(testDriver); !slices.Equal(def.Keys(), []string{"need", "count", "endpoint"}) {
		t.Errorf("current keys: %v", def.Keys())
	}

	newFn := func(machine.Config) (machine.Driver, error) { return nil, nil }
	validate := func(json.RawMessage) error { return nil }
	for name, r := range map[string]machine.Registration{
		"no validator": {New: newFn},
		"twice": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: machine.ConfigString}, {Key: "a", Type: machine.ConfigString}}}},
		"a bad type": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: "list"}}}},
		"a secret type": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: "secret"}}}},
		"a retired alias less privileged": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{
				{Key: "a", Type: machine.ConfigString, Privileged: true},
				{Key: "old", Type: machine.ConfigString, Retired: true, ReplacedBy: "a"}}}},
		"a retired alias of nothing": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{
				{Key: "old", Type: machine.ConfigString, Retired: true, ReplacedBy: "a"}}}},
		"a format on a field": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: machine.ConfigString, Format: machine.OCIImage}}}},
		"a base of an unknown format": {New: newFn, Validate: validate,
			Definition: machine.Definition{Base: &machine.ConfigField{Type: machine.ConfigString, Format: "tarball"}}},
		"an OCI image base not a string": {New: newFn, Validate: validate,
			Definition: machine.Definition{Base: &machine.ConfigField{Type: machine.ConfigBoolean, Format: machine.OCIImage}}},
		"a base with a key": {New: newFn, Validate: validate,
			Definition: machine.Definition{Base: &machine.ConfigField{Key: "base"}}},
		"a secret of another type": {New: newFn, Validate: validate,
			Definition: machine.Definition{Secrets: []machine.SecretField{{Key: "k", Type: machine.ConfigString, Env: []string{"K"}}}}},
		"a secret from no variable": {New: newFn, Validate: validate,
			Definition: machine.Definition{Secrets: []machine.SecretField{{Key: "k", Type: machine.ConfigSecret}}}},
		"two secrets": {New: newFn, Validate: validate,
			Definition: machine.Definition{Secrets: []machine.SecretField{
				{Key: "k", Type: machine.ConfigSecret, Env: []string{"K"}}, {Key: "t", Type: machine.ConfigSecret, Env: []string{"T"}}}}},
		"a secret with a field's key": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "k", Type: machine.ConfigString}},
				Secrets: []machine.SecretField{{Key: "k", Type: machine.ConfigSecret, Env: []string{"K"}}}}},
		"a send in no place": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Hosts: []string{"h:443"}})},
		"a send in two places": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Hosts: []string{"h:443"}, Header: "A", JSONField: "k"})},
		"a send over another protocol": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: "smtp", Hosts: []string{"h:25"}, Header: "A"})},
		"a send to no host": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Header: "A"})},
		"a send to a host with no port": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Hosts: []string{"h"}, Header: "A"})},
		"a send to an unknown field": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Endpoint: "nope", Header: "A"})},
		"a send to a field not privileged": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Endpoint: "plain", Header: "A"})},
		"a send to a field with no default and no hosts": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Endpoint: "bare", Header: "A"})},
		"an agent in a field not privileged": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: machine.ConfigString, AgentOS: machine.Linux}}}},
		"an agent in a field with a default": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: machine.ConfigString, Privileged: true, Default: "/x", AgentOS: machine.Linux}}}},
		"an agent in a field not a string": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: machine.ConfigBoolean, Privileged: true, AgentOS: machine.Linux}}}},
		"an agent for no guest OS": {New: newFn, Validate: validate,
			Definition: machine.Definition{ConfigFields: []machine.ConfigField{{Key: "a", Type: machine.ConfigString, Privileged: true, AgentOS: "plan9"}}}},
		"a send to a relative path": {New: newFn, Validate: validate,
			Definition: secretSentTo(machine.SecretSend{Protocol: machine.SendHTTPS, Endpoint: "url", Path: "api/", Header: "A"})},
		"in-machine auth by an unknown field": {New: newFn, Validate: validate,
			Definition: inMachine("nope", machine.MachineEndpoint{Gateway: true, Port: 1})},
		"in-machine auth by a string": {New: newFn, Validate: validate,
			Definition: inMachine("name", machine.MachineEndpoint{Gateway: true, Port: 1})},
		"in-machine auth by a field not privileged": {New: newFn, Validate: validate,
			Definition: inMachine("plain", machine.MachineEndpoint{Gateway: true, Port: 1})},
		"in-machine auth by a field on by default": {New: newFn, Validate: validate,
			Definition: inMachine("default", machine.MachineEndpoint{Gateway: true, Port: 1})},
		"in-machine auth by a field on by default as 1": {New: newFn, Validate: validate,
			Definition: inMachine("one", machine.MachineEndpoint{Gateway: true, Port: 1})},
		"in-machine auth by a retired field": {New: newFn, Validate: validate,
			Definition: inMachine("retired", machine.MachineEndpoint{Gateway: true, Port: 1})},
		"in-machine auth from no endpoint": {New: newFn, Validate: validate,
			Definition: inMachine("on")},
		"in-machine auth from the gateway and a host": {New: newFn, Validate: validate,
			Definition: inMachine("on", machine.MachineEndpoint{Gateway: true, Host: "10.0.0.1", Port: 1})},
		"in-machine auth from neither": {New: newFn, Validate: validate,
			Definition: inMachine("on", machine.MachineEndpoint{Port: 1})},
		"in-machine auth from no port": {New: newFn, Validate: validate,
			Definition: inMachine("on", machine.MachineEndpoint{Gateway: true})},
		"in-machine auth from a port out of range": {New: newFn, Validate: validate,
			Definition: inMachine("on", machine.MachineEndpoint{Host: "h", Port: 65536})},
		"in-machine auth from a host with a port": {New: newFn, Validate: validate,
			Definition: inMachine("on", machine.MachineEndpoint{Host: "h:80", Port: 80})},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("registered a driver with %s", name)
				}
			}()
			// Each panics before it registers, so a rerun registers none.
			machine.Register("bad-"+strings.ReplaceAll(name, " ", "-"), r)
		}()
	}
}

// inMachine is a definition whose in-machine auth is turned on by field and
// fetched from endpoints.
func inMachine(field string, endpoints ...machine.MachineEndpoint) machine.Definition {
	return machine.Definition{
		ConfigFields: []machine.ConfigField{
			{Key: "on", Type: machine.ConfigBoolean, Privileged: true},
			{Key: "name", Type: machine.ConfigString, Privileged: true},
			{Key: "plain", Type: machine.ConfigBoolean},
			{Key: "retired", Type: machine.ConfigBoolean, Privileged: true, Retired: true},
			{Key: "default", Type: machine.ConfigBoolean, Privileged: true, Default: "true"},
			{Key: "one", Type: machine.ConfigBoolean, Privileged: true, Default: "1"},
		},
		InMachine: &machine.InMachineAuth{Field: field, Endpoints: endpoints},
	}
}

// secretSentTo is a definition whose one secret is sent as send, beside
// fields send can name: url (privileged, with a default), plain (not
// privileged), and bare (privileged, with no default).
func secretSentTo(send machine.SecretSend) machine.Definition {
	return machine.Definition{
		ConfigFields: []machine.ConfigField{
			{Key: "url", Type: machine.ConfigString, Privileged: true, Default: "https://h/"},
			{Key: "plain", Type: machine.ConfigString, Default: "https://h/"},
			{Key: "bare", Type: machine.ConfigString, Privileged: true},
		},
		Secrets: []machine.SecretField{{Key: "k", Type: machine.ConfigSecret, Env: []string{"K"}, Sends: []machine.SecretSend{send}}},
	}
}
