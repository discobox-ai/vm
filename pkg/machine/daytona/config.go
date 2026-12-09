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
	// defaultBaseURL is Daytona's v2 API (the platform whose every Linux
	// sandbox is a Firecracker VM), below which every path is.
	defaultBaseURL = "https://api.daytona.com"
	// apiHost is defaultBaseURL's HOST:PORT, the one host the key is sent
	// to where no baseUrl is configured.
	apiHost = "api.daytona.com:443"
)

// Config is the daytona driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215).
type Config struct {
	// Region is the Daytona region a new sandbox is made in (region_id),
	// such as us-east, or earth for anywhere: GET /regions lists them. It
	// is required, as archil's and boxd's are, so where a VM is billed is
	// never a default that changed. It scopes the pool too: a sandbox is
	// labeled with the region, and a driver sees only its own region's
	// VMs.
	Region string `json:"region,omitempty"`
	// BaseURL is an API in place of Daytona's, for a test. It is sent the
	// key.
	BaseURL string `json:"baseUrl,omitempty"`
}

// Definition describes the daytona driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as Daytona's Firecracker sandboxes, in the cloud, from any host.",
		// Create sizes the sandbox (cores and memory, reserved and at most).
		Sizes: true,
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv, Format: machine.OCIImage, Placeholder: "debian:sid",
			Description: "The public OCI image a fresh VM runs, pulled into the Daytona project once; empty is Daytona's default image."},
		ConfigFields: []machine.ConfigField{
			{Key: "region", Label: "Region", Type: machine.ConfigString, Env: RegionEnv, Required: true, Placeholder: "us-east",
				Description: "The Daytona region the driver's sandboxes are made in, such as us-east, or earth for anywhere (GET /regions lists them)."},
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "An API's URL in place of Daytona's, for a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "dtn_...",
			Description: "A Daytona project API key, from the Daytona dashboard, with the sandboxes and images permissions.",
			Sends: []machine.SecretSend{
				// Every API call's bearer (api.call), at baseUrl, or else
				// Daytona's API. The toolbox, each sandbox's in-guest API,
				// is called with a token minted for that sandbox alone
				// (api.accessToken), never with the key.
				{Endpoint: "baseUrl", Hosts: []string{apiHost}, Protocol: machine.SendHTTPS, Path: "/",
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
		return cfg, fmt.Errorf("daytona: configuration: region is required: the Daytona region the driver's sandboxes are made in, such as us-east, or earth for anywhere")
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
