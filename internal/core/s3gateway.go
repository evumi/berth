package core

import "strconv"

// The environment-local S3 gateway (docs/ARCHITECTURE.md "Object storage gateway"): an agent
// listens on every environment bridge's gateway address and forwards, unparsed, to the project's
// storage members. The hostname resolves to that gateway inside the container (/etc/hosts), so
// BERTH_S3_INTERNAL_ENDPOINT is the same string on every node.
const (
	// S3GatewayHost is the name an application signs: SigV4 covers the Host header, which is
	// "s3.berth.invalid:7305" because the gateway forwards the bytes as they come.
	S3GatewayHost = "s3.berth.invalid"
	// S3GatewayPort sits next to the config (7300) and KV (7301) listeners, below the shared
	// preview database gateways (7310 and up).
	S3GatewayPort = 7305
	// S3ReadGatewayPort is the read-only listener next to it: GET and HEAD only, served by the
	// nearest read standby (WP4b). Its requests are signed for "s3.berth.invalid:7306".
	S3ReadGatewayPort = 7306
	// EnvS3InternalEndpoint is injected next to the public BERTH_S3_ENDPOINT, only on nodes whose
	// agent advertises Hello.s3_gateway.
	EnvS3InternalEndpoint = "BERTH_S3_INTERNAL_ENDPOINT"
)

// The read variables of a binding of a project with read standbys: a read-only credential and
// the endpoint to send reads to. Without a gateway on the node the endpoint is the public one.
const (
	EnvS3ReadEndpoint        = "BERTH_S3_READ_ENDPOINT"
	EnvS3ReadAccessKeyID     = "BERTH_S3_READ_ACCESS_KEY_ID"
	EnvS3ReadSecretAccessKey = "BERTH_S3_READ_SECRET_ACCESS_KEY"
)

// S3ReadInternalEndpoint is the read gateway's address (EnvS3ReadEndpoint on nodes that run it).
func S3ReadInternalEndpoint() string {
	return "http://" + S3GatewayHost + ":" + strconv.Itoa(S3ReadGatewayPort)
}

// S3InternalEndpoint is the value of EnvS3InternalEndpoint.
func S3InternalEndpoint() string {
	return "http://" + S3GatewayHost + ":" + strconv.Itoa(S3GatewayPort)
}
