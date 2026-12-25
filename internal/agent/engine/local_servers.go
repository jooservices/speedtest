package engine

// localLibreServers keeps the validated local catalog and the exact payload
// handed to the CLI. The private profile can continue using its configured URL.
type localLibreServers struct {
	payload []byte
	options []ServerOption
}
