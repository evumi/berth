package dbbrowse

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// redisStreamPeer speaks just enough RESP for AUTH, TYPE and XRANGE: entries of one
// stream entry id each followed by `fields` one-character field/value elements.
func redisStreamPeer(t *testing.T, entries, fields int) container.InspectResponse {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	body := strings.Repeat("$1\r\nx\r\n", fields)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
					args := make([]string, 0, n)
					for range n {
						l, err := r.ReadString('\n')
						if err != nil {
							return
						}
						size, _ := strconv.Atoi(strings.TrimSpace(l[1:]))
						buf := make([]byte, size+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:size]))
					}
					var werr error
					switch args[0] {
					case "TYPE":
						_, werr = io.WriteString(conn, "+stream\r\n")
					case "XRANGE":
						_, werr = io.WriteString(conn, "*"+strconv.Itoa(entries)+"\r\n")
						for range entries {
							if werr == nil {
								_, werr = io.WriteString(conn, "*2\r\n$3\r\n1-0\r\n*"+strconv.Itoa(fields)+"\r\n"+body)
							}
						}
					default:
						_, werr = io.WriteString(conn, "+OK\r\n")
					}
					if werr != nil {
						return
					}
				}
			}()
		}
	}()
	ap := netip.MustParseAddrPort(ln.Addr().String())
	port, _ := network.PortFrom(6379, network.TCP)
	var c container.InspectResponse
	c.NetworkSettings = &container.NetworkSettings{}
	c.NetworkSettings.Ports = network.PortMap{port: {{HostIP: ap.Addr(), HostPort: strconv.Itoa(int(ap.Port()))}}}
	return c
}

func TestRedisStreamWithTinyFieldsIsBoundedBeforeDecoding(t *testing.T) {
	// 20 entries of 65000 one-character elements: 1.3M elements, about 2.6 MB of payload.
	c := redisStreamPeer(t, 20, 65000)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := (&Runner{}).redis(context.Background(), &agentpb.DatabaseBrowse{Kind: "redis", Collection: "events"}, c, map[string]string{})
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("oversized stream accepted")
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Fatalf("decoding allocated %d MiB before refusing", got>>20)
	}
}

func TestRedisStreamWithinBoundsStillBrowses(t *testing.T) {
	c := redisStreamPeer(t, 2, 100)
	out, err := (&Runner{}).redis(context.Background(), &agentpb.DatabaseBrowse{Kind: "redis", Collection: "events"}, c, map[string]string{})
	if err != nil || len(out.Rows) != 1 || out.Rows[0][0] != "stream" {
		t.Fatalf("%+v %v", out, err)
	}
}
