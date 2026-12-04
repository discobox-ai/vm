package daytona

import (
	"encoding/json"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls Daytona with.
	APIKeyEnv = "DAYTONA_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// RegionEnv is where the command line reads Config.Region from.
	RegionEnv = "DAYTONA_REGION"
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "DAYTONA_BASE_URL"
	// defaultBaseURL is Daytona's API, below which every path is /api/...
	defaultBaseURL = "https://app.daytona.io"
	// toolboxHost is where Daytona's toolbox proxy serves each sandbox's
	// in-guest API, below /toolbox (Sandbox.toolboxProxyUrl).
	toolboxHost = "proxy.app.daytona.io"
)

// Config is the daytona driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215).
type Config struct {
	// Region is the Daytona target a new sandbox is made in
	// (CreateSandbox.target: us or eu). It is required, as archil's and
	// boxd's are, so where a VM is billed is never a default that changed.
	// It does not scope a pool: Daytona's API and its sandbox names are the
	// organization's, so a pool lists its VMs in every region.
	Region string `json:"region,omitempty"`
	// BaseURL is an API in place of Daytona's, for a test. It is sent the
	// key, and so is the toolbox below it (BaseURL/toolbox).
	BaseURL string `json:"baseUrl,omitempty"`
}

// Definition describes the daytona driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as Daytona container sandboxes, in the cloud, from any host.",
		// No Sizes: a sandbox's size is its snapshot's, and Daytona refuses
		// cpu and memory on a create from a snapshot, so a size is ignored
		// and an embedder refuses one.
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv,
			Description: "The Daytona snapshot a fresh VM is made from, by name: one of a container. Empty is Daytona's default snapshot."},
		ConfigFields: []machine.ConfigField{
			{Key: "region", Label: "Region", Type: machine.ConfigString, Env: RegionEnv, Required: true, Placeholder: "us",
				Description: "The Daytona region (target) the driver's sandboxes are made in, such as us or eu."},
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "An API's URL in place of Daytona's, for a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv},
			Description: "A Daytona API key, from the Daytona dashboard.",
			Sends: []machine.SecretSend{
				// Every API call's bearer (api.call), at baseUrl, or else
				// Daytona's API.
				{Endpoint: "baseUrl", Hosts: []string{"app.daytona.io:443"}, Protocol: machine.SendHTTPS, Path: "/api/",
					Header: "Authorization", ValuePrefix: "Bearer "},
				// Every toolbox call's bearer (api.toolbox), below
				// Daytona's toolbox proxy, or below baseUrl's /toolbox for
				// a test: the only toolbox URL api.toolboxBase accepts.
				{Endpoint: "baseUrl", Hosts: []string{toolboxHost + ":443"}, Protocol: machine.SendHTTPS, Path: "/toolbox/",
					Header: "Authorization", ValuePrefix: "Bearer "},
			},
		}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("daytona", config)
	if err != nil {
		return cfg, err
	}
	if cfg.Region == "" {
		return cfg, fmt.Errorf("daytona: configuration: region is required: the Daytona region (target) the driver's sandboxes are made in, such as us or eu")
	}
	if cfg.BaseURL != "" {
		return cfg, machine.CheckKeyURL("daytona", "baseUrl", cfg.BaseURL)
	}
	return cfg, nil
}

// Validate checks the daytona driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
