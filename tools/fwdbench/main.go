// Command fwdbench compares the agent's native forwarder (internal/agent/netfwd) with the HAProxy
// containers it replaces (the per-database Redis proxy and the per-environment envproxy), on
// this host's Docker, for a replicated Redis.
//
// Usage:
//
//	go run ./tools/fwdbench run [-runs 5] [-n 200000] [-out tools/fwdbench/results.md]
//	go run ./tools/fwdbench forward -route 'name|listen|member,member' ...   (started by run)
//	fwdbench latency -addr host:port ...                                    (run inside a client container)
//	go run ./tools/fwdbench tls [-runs 5] [-connects 500] [-out FILE]       (external TLS: HAProxy vs dataplane)
//	fwdbench tlslatency -addr host:port -server-name IP ...                  (run inside a client container)
//
// run creates its own labelled (berth.test=1) networks and containers named berth-fwdtest-bench-*,
// removes them when it ends (also on Ctrl-C), starts the forwarder as a child process and kills
// it again. It needs Docker and, when this binary is not static, a Go toolchain to build a static
// copy for the client containers. The method is described in results.md.
package main

import (
	"fmt"
	"os"
)

const usage = `fwdbench: forwarder vs HAProxy benchmark for replicated Redis.

Subcommands:
  run      build the topology, run every measurement, write the report (see run -h)
  forward  run a netfwd.Forwarder (started by run; probe password in FWDBENCH_PROBE_PASSWORD)
  latency  connect/PING latency client (run inside a container; password in FWDBENCH_PASSWORD)
  tls      external TLS port: HAProxy proxy TLS frontend vs the dataplane's TLS route (see tls -h)
  tlslatency  TLS handshake/PING latency client (run inside a container)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = runCmd(os.Args[2:])
	case "forward":
		err = forwardCmd(os.Args[2:])
	case "latency":
		err = latencyCmd(os.Args[2:])
	case "tls":
		err = tlsCmd(os.Args[2:])
	case "tlslatency":
		err = tlsLatencyCmd(os.Args[2:])
	case "-h", "-help", "--help", "help":
		fmt.Fprint(os.Stdout, usage)
		return
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fwdbench:", err)
		os.Exit(1)
	}
}
