package boat

import (
	"encoding/json"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls Boat with.
	APIKeyEnv = "BOAT_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "BOAT_BASE_URL"
	// defaultBaseURL is Boat's host, at which every path is below apiPath.
	defaultBaseURL = "https://boat.dev"
	// apiPath is where Boat's v1 API is on its host.
	apiPath = "/api/v1"
	// Base is the one base Boat has, its Ubuntu: every sandbox is made
	// from it, and a create names no image.
	Base = "ubuntu"
	// apiHost is defaultBaseURL's HOST:PORT, the one host the key is sent
	// to where no baseUrl is configured.
	apiHost = "boat.dev:443"
)

// Config is the boat driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215). Boat has no region to pick: its machines are in
// Germany, Finland and France (Boat's site, read Dec 8, 2026), and a
// create takes no region.
type Config struct {
	// BaseURL is a host in place of Boat's, for a test, whose API is at
	// /api/v1 below it, as Boat's is. It is sent the key.
	BaseURL string `json:"baseUrl,omitempty"`
}

// Definition describes the boat driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as Boat's persistent Ubuntu sandboxes, in the cloud, from any host.",
		// Create takes only a size that is exactly one of Boat's (vCPUs or
		// memory alone naming the one that has it), and refuses any other
		// (sizeFor), so a VM runs at the size asked.
		Sizes: true,
		// A fresh VM is Boat's Ubuntu, the only image Boat runs: the base
		// is declared so a fresh VM is taken, and New refuses any other.
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv, Default: Base,
			Description: "Boat's Ubuntu, the one image a Boat sandbox runs: empty or " + Base + "; any other is refused."},
		ConfigFields: []machine.ConfigField{
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "An API's URL in place of Boat's, for a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "boat_...",
			Description: "A Boat API key, from the Boat dashboard or `boat api-key create`.",
			Sends: []machine.SecretSend{
				// Every API call's bearer (api.call), at baseUrl, or else
				// Boat's API. The guest is reached over SSH with a key of
				// the driver's own, never with this one.
				{Endpoint: "baseUrl", Hosts: []string{apiHost}, Protocol: machine.SendHTTPS, Path: apiPath + "/",
					Header: "Authorization", ValuePrefix: "Bearer "},
			},
		}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("boat", config)
	if err != nil {
		return cfg, err
	}
	if cfg.BaseURL != "" {
		return cfg, machine.CheckKeyURL("boat", "baseUrl", cfg.BaseURL)
	}
	return cfg, nil
}

// Validate checks the boat driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
