package core

// TailscaleVersion is the Tailscale client Berth installs on elastic nodes and golden images,
// and names in the node installer. Pinned because clients from 1.106 on open with a handshake
// that older peers never answer when Headscale is older than 0.29.8 (juanfont/headscale#3724):
// one node installed with "latest" then loses every other node. Raise it together with the
// Headscale version in docs/DEPLOYMENT.md and internal/panel/mesh/mesh_docker_test.go.
const TailscaleVersion = "1.104.7"
