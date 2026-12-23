package boxd

import (
	"encoding/json"
	"errors"
	"net"
	"regexp"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// AddrEnv is where the command line reads Config.Addr from.
	AddrEnv = "BOXD_GRPC_ADDR"
	// TokenURLEnv is where the command line reads Config.TokenURL from.
	TokenURLEnv = "BOXD_TOKEN_URL" //nolint:gosec // G101: an environment variable's name, not a credential
	// RegionEnv is where the command line reads Config.Region from.
	RegionEnv = "BOXD_REGION"
	// InMachineEnv is where the command line reads Config.InMachine from.
	InMachineEnv = "BOXD_IN_MACHINE"
	// AccountInGuestEnv is where the command line reads
	// Config.AccountInGuest from.
	AccountInGuestEnv = "BOXD_ACCOUNT_IN_GUEST"

	defaultAddr     = "boxd.sh:9443"
	defaultTokenURL = "https://app.boxd.sh/api/v1/auth/token" //nolint:gosec // G101: an endpoint URL, not a credential
)

// regionID is the shape of a boxd region's ID: a short lowercase code. Which
// regions there are is boxd's, and is asked only once the driver calls one.
var regionID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Config is the boxd driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215): the cluster it calls.
type Config struct {
	// Addr is the cluster's home gRPC API, HOST:PORT, always over TLS.
	// Empty is boxd.sh's.
	Addr string `json:"addr,omitempty"`
	// TokenURL is where an API key is exchanged for a token. Empty is
	// boxd.sh's.
	TokenURL string `json:"tokenUrl,omitempty"`
	// Region picks the endpoint the home endpoint names for it
	// (ListRegions), for the calls that are the region's: every call on a
	// machine or a snapshot. It is required: boxd's own default (the org's,
	// set in its console) can change under a pool, and not every credential
	// may read it, so a driver that followed it would lose sight of its VMs.
	// A region boxd does not list, or one the key's org has not enabled,
	// fails Check and every such call: the list is boxd's, and is read only
	// once it is used.
	Region string `json:"region,omitempty"`
	// InMachine, with no key (machine.Config.Keys nil), authenticates as
	// the boxd machine the driver runs on: its owner's token, which the
	// machine's metadata adapter mints. A key, when given, is used instead.
	// It is privileged: it acts as the host machine's owner.
	InMachine bool `json:"inMachine,omitempty"`
	// AccountInGuest makes the driver create machines without boxd's
	// isolated. A fresh machine, and a restore of a committed VM whose
	// machine was not isolated, then hold the account as boxd gives it: the
	// in-VM CLI and its token, the git credential helper, the integrations,
	// the default network and its peers, and the metadata adapter that
	// mints the owner's token. A restore of a committed VM whose machine was
	// isolated stays isolated, as boxd's restores are one-way. It is
	// privileged: a guest of such a driver holds what the driver's key
	// reaches. Off, the default, every machine is isolated.
	AccountInGuest bool `json:"accountInGuest,omitempty"`
}

// Definition describes the boxd driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as boxd microVMs, in the cloud, from any host.",
		// Create sizes the machine (VmConfig), and a boot resizes it to its VM's size.
		Sizes: true,
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv,
			Description: "The boxd image a fresh VM is made from; empty is boxd's default image."},
		ConfigFields: []machine.ConfigField{
			{Key: "addr", Label: "gRPC Address", Type: machine.ConfigString, Env: AddrEnv, Default: defaultAddr, Advanced: true, Privileged: true,
				Description: "The boxd cluster's home gRPC API, as HOST:PORT, always over TLS; it is sent the key."},
			{Key: "tokenUrl", Label: "Token URL", Type: machine.ConfigString, Env: TokenURLEnv, Default: defaultTokenURL, Advanced: true, Privileged: true,
				Description: "Where the cluster exchanges an API key for a token; it is sent the key."},
			{Key: "region", Label: "Region", Type: machine.ConfigString, Env: RegionEnv, Required: true, Placeholder: "fra",
				Description: "The boxd region the driver's machines and snapshots are in, such as fra or nyc; the driver lists and makes only that region's. fra, the home region, is where a pool made before it was required keeps its VMs."},
			{Key: "inMachine", Label: "In-Machine Auth", Type: machine.ConfigBoolean, Env: InMachineEnv, Default: "false", Privileged: true,
				Description: "With no API key, authenticate as the boxd machine the driver runs on: the token its metadata adapter (port 9002 on the default gateway) mints for the machine's owner, which reaches every machine of the owner's in the org. A machine that is isolated has no adapter. An API key, when given, is used instead. The owner's org and personal scope must hold no host-bound secret, as for a member key. It works on a private machine only: boxd gives a machine shared with an org, as every one an org key makes is, a token that cannot run the driver. A driver makes a machine that is not isolated only with accountInGuest."},
			{Key: "accountInGuest", Label: "Account in Guest", Type: machine.ConfigBoolean, Env: AccountInGuestEnv, Default: "false", Privileged: true,
				Description: "Make machines that are not isolated, so their guests hold the account: the in-VM boxd CLI and its token, the git credential helper, the integrations, the org's default network, and the metadata adapter, whose token reaches every machine of the owner's in the org. It applies to every machine the driver makes. A committed VM whose machine was isolated is still restored isolated. A driver with it on makes no VM that reaches one VM alone, and the VM such a fenced VM reaches has to be made with it on."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv, TokenEnv}, Placeholder: "bxd_...",
			Description: "A boxd API key (bxd_...), from `boxd auth keys create`, which the driver exchanges for a token at tokenUrl; or a token, which it sends as it is. A member key makes machines private to its owner. An org key (`--kind org`) makes machines shared with the org. Every member of the org can open a shell on each of them, and reach each committed VM, which keeps what is on its disk after the machine is gone. The org must hold no host-bound secret (one with hosts) that reaches the machines, because boxd lets a machine reach such a secret's hosts whatever its egress allowlist says. For a member key those are secrets of scope all or private, and the owner's personal ones, and the check refuses the key while there is one. For an org key those are secrets of scope all or shared, and the check cannot see them. An org key makes no VM that reaches one VM alone, because it has not been shown on boxd that the limit holds with one. A pool keeps the kind of key it was made with: remove its VMs before changing to a key of the other kind.",
			Sends: []machine.SecretSend{
				// An API key goes only to the token exchange (client.exchange).
				{Prefix: apiKeyPrefix, Endpoint: "tokenUrl", Protocol: machine.SendHTTPS, Method: "POST", JSONField: "api_key"},
				// A token is every call's bearer (client.authorize), at the
				// home endpoint and the region's, which ListRegions names.
				{Endpoint: "addr", Listed: true, Protocol: machine.SendGRPC, Method: "POST", Path: "/" + serviceName + "/",
					Header: "authorization", ValuePrefix: "Bearer "},
			},
		}},
		// The metadata adapter (vmToken) on the machine's default gateway.
		InMachine: &machine.InMachineAuth{Field: "inMachine",
			Endpoints: []machine.MachineEndpoint{{Gateway: true, Port: metadataPortNumber}}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("boxd", config)
	if err != nil {
		return cfg, err
	}
	if cfg.Addr == "" {
		cfg.Addr = defaultAddr
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = defaultTokenURL
	}
	if host, port, err := net.SplitHostPort(cfg.Addr); err != nil || host == "" || port == "" {
		return cfg, errors.New("boxd: configuration: addr: not HOST:PORT")
	}
	if err := machine.CheckKeyURL("boxd", "tokenUrl", cfg.TokenURL); err != nil {
		return cfg, err
	}
	if cfg.Region == "" {
		return cfg, errors.New("boxd: configuration: region is required: the boxd region the driver's machines and snapshots are in, such as fra or nyc (fra, the home region, keeps the VMs of a pool made before it was required)")
	}
	if !regionID.MatchString(cfg.Region) {
		return cfg, errors.New("boxd: configuration: region: not a boxd region ID, such as fra or nyc")
	}
	return cfg, nil
}

// Validate checks the boxd driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
