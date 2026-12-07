package machine

// ResourceKind identifies a provider record independently of its VM.
type ResourceKind string

const (
	ResourceMachine  ResourceKind = "machine"
	ResourceSnapshot ResourceKind = "snapshot"
	ResourceSandbox  ResourceKind = "sandbox"
	ResourceDisk     ResourceKind = "disk"
)

// PoolResource is a provider record in the queried pool and region. Name is
// the logical VM name, which multiple provider records can share.
type PoolResource struct {
	Kind         ResourceKind
	ID           string
	Name         string
	ProviderName string
	Status       string
}
