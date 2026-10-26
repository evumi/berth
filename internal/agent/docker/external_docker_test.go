//go:build docker

package docker

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

const imgPostgres = "postgres:17.11-alpine"

// A database with external access: the container port is published a second time, on every
// host address, at the fixed host port, and a client on the host connects there with the
// generated credentials. The backend publish stays on the backend address. Host iptables are
// never touched here (BERTH-EXTERNAL rendering is tested in internal/agent/eastwest).
func TestExternalPortPostgres(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	netName := "berth-test-" + run
	if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netName}); err != nil {
		t.Fatal(err)
	}
	hostPort := freeTestPort(t)
	password := randomPassword(t)
	req := &agentpb.RunContainer{
		InstanceId: "inst-" + run, Image: imgPostgres, Name: "berth-test-pg-" + run,
		Network: netName, NetworkAliases: []string{"main-db"},
		Env:           map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": password, "POSTGRES_DB": "app"},
		Labels:        map[string]string{"berth.service": "svc_pg"},
		ContainerPort: 5432, CpuMilli: 500, MemoryMb: 256,
		ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: int32(hostPort), AllowCidrs: []string{"127.0.0.0/8"}}},
	}
	res, err := r.RunContainer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ExternalHostPorts) != 1 || int(res.ExternalHostPorts[0]) != hostPort {
		t.Fatalf("external host ports %v", res.ExternalHostPorts)
	}
	if !strings.HasPrefix(res.BackendAddr, "127.0.0.1:") || strings.HasSuffix(res.BackendAddr, ":"+strconv.Itoa(hostPort)) {
		t.Fatalf("backend addr %q must be the backend publish, not the external port", res.BackendAddr)
	}
	ins, err := r.cli.ContainerInspect(ctx, res.ContainerId, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	specs, err := ParseExternalLabel(ins.Container.Config.Labels[LabelExternal])
	if err != nil || len(specs) != 1 || specs[0].HostPort != hostPort || specs[0].AllowCIDRs[0] != "127.0.0.0/8" {
		t.Fatalf("label %v %v", specs, err)
	}
	var unspecified bool
	for _, b := range ins.Container.HostConfig.PortBindings {
		for _, x := range b {
			if x.HostPort == strconv.Itoa(hostPort) && !x.HostIP.IsValid() {
				unspecified = true
			}
		}
	}
	if !unspecified {
		t.Fatalf("external binding is not on every address: %+v", ins.Container.HostConfig.PortBindings)
	}
	list, err := r.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ContainerId == res.ContainerId && c.BackendAddr != res.BackendAddr {
			t.Fatalf("ListManaged backend %q, want %q", c.BackendAddr, res.BackendAddr)
		}
	}

	// From the host, on loopback and on a non-loopback host address (the DNAT path).
	targets := []string{net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort))}
	if a := hostIPv4(); a != "" {
		targets = append(targets, net.JoinHostPort(a, strconv.Itoa(hostPort)))
	}
	deadline := time.Now().Add(90 * time.Second)
	for _, target := range targets {
		var lastErr error
		for {
			v, err := pgQueryOne(target, "app", "app", password, "SELECT 40 + 2")
			if err == nil {
				if v != "42" {
					t.Fatalf("%s: SELECT returned %q", target, v)
				}
				break
			}
			lastErr = err
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v", target, lastErr)
			}
			time.Sleep(time.Second)
		}
		if _, err := pgQueryOne(target, "app", "app", password+"x", "SELECT 1"); err == nil || !strings.Contains(err.Error(), "authentication") {
			t.Fatalf("%s: a wrong password must fail authentication, got %v", target, err)
		}
	}
	// The container restarts with the same external port (the reservation is the panel's job,
	// the binding Docker's).
	again, err := r.RunContainer(ctx, req)
	if err != nil || again.ContainerId != res.ContainerId || len(again.ExternalHostPorts) != 1 {
		t.Fatalf("second run %+v %v", again, err)
	}
}

func freeTestPort(t *testing.T) int {
	t.Helper()
	for i := 0; i < 50; i++ {
		n, _ := rand.Int(rand.Reader, big.NewInt(3000))
		p := 26000 + int(n.Int64())
		l, err := net.Listen("tcp", ":"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		_ = l.Close()
		return p
	}
	t.Fatal("no free test port")
	return 0
}

func randomPassword(t *testing.T) string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hostIPv4() string {
	as, _ := net.InterfaceAddrs()
	for _, a := range as {
		p, err := netip.ParsePrefix(a.String())
		if err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() && !p.Addr().IsLinkLocalUnicast() {
			return p.Addr().String()
		}
	}
	return ""
}

// pgQueryOne connects, authenticates with SCRAM-SHA-256 (Postgres 17's default) and returns the
// first column of the first row of query. Just enough of the v3 protocol for this test.
func pgQueryOne(addr, user, db, password, query string) (string, error) {
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)

	var startup []byte
	startup = binary.BigEndian.AppendUint32(startup, 196608)
	for _, kv := range []string{"user", user, "database", db} {
		startup = append(append(startup, kv...), 0)
	}
	startup = append(startup, 0)
	if _, err := c.Write(binary.BigEndian.AppendUint32(nil, uint32(len(startup)+4))); err != nil {
		return "", err
	}
	if _, err := c.Write(startup); err != nil {
		return "", err
	}
	send := func(typ byte, body []byte) error {
		msg := append([]byte{typ}, binary.BigEndian.AppendUint32(nil, uint32(len(body)+4))...)
		_, err := c.Write(append(msg, body...))
		return err
	}
	read := func() (byte, []byte, error) {
		h := make([]byte, 5)
		if _, err := io.ReadFull(br, h); err != nil {
			return 0, nil, err
		}
		body := make([]byte, binary.BigEndian.Uint32(h[1:])-4)
		_, err := io.ReadFull(br, body)
		return h[0], body, err
	}
	pgErr := func(body []byte) error {
		for _, f := range strings.Split(string(body), "\x00") {
			if strings.HasPrefix(f, "M") {
				return errors.New(f[1:])
			}
		}
		return errors.New("postgres error")
	}

	nonce := randomNonce()
	clientFirstBare := "n=,r=" + nonce
	var serverFirst, authMsg string
	var salted []byte
	for {
		typ, body, err := read()
		if err != nil {
			return "", err
		}
		switch typ {
		case 'E':
			return "", pgErr(body)
		case 'R':
			switch binary.BigEndian.Uint32(body) {
			case 0: // ok
			case 10: // SASL
				msg := append([]byte("SCRAM-SHA-256\x00"), binary.BigEndian.AppendUint32(nil, uint32(len("n,,"+clientFirstBare)))...)
				if err := send('p', append(msg, "n,,"+clientFirstBare...)); err != nil {
					return "", err
				}
			case 11: // SASL continue
				serverFirst = string(body[4:])
				attrs := scramAttrs(serverFirst)
				salt, _ := base64.StdEncoding.DecodeString(attrs["s"])
				iter, _ := strconv.Atoi(attrs["i"])
				if !strings.HasPrefix(attrs["r"], nonce) {
					return "", errors.New("bad server nonce")
				}
				salted, err = pbkdf2.Key(sha256.New, password, salt, iter, 32)
				if err != nil {
					return "", err
				}
				final := "c=biws,r=" + attrs["r"]
				authMsg = clientFirstBare + "," + serverFirst + "," + final
				clientKey := hmacSHA(salted, "Client Key")
				stored := sha256.Sum256(clientKey)
				sig := hmacSHA(stored[:], authMsg)
				proof := make([]byte, len(clientKey))
				for i := range clientKey {
					proof[i] = clientKey[i] ^ sig[i]
				}
				if err := send('p', []byte(final+",p="+base64.StdEncoding.EncodeToString(proof))); err != nil {
					return "", err
				}
			case 12: // SASL final: check the server signature
				serverKey := hmacSHA(salted, "Server Key")
				want := "v=" + base64.StdEncoding.EncodeToString(hmacSHA(serverKey, authMsg))
				if string(body[4:]) != want {
					return "", errors.New("bad server signature")
				}
			default:
				return "", fmt.Errorf("unsupported auth %d", binary.BigEndian.Uint32(body))
			}
		case 'Z': // ready for query
			if err := send('Q', append([]byte(query), 0)); err != nil {
				return "", err
			}
			for {
				typ, body, err := read()
				if err != nil {
					return "", err
				}
				switch typ {
				case 'E':
					return "", pgErr(body)
				case 'D':
					if binary.BigEndian.Uint16(body) < 1 {
						return "", errors.New("empty row")
					}
					n := int32(binary.BigEndian.Uint32(body[2:]))
					return string(body[6 : 6+n]), nil
				}
			}
		}
	}
}

func scramAttrs(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func hmacSHA(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

func randomNonce() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawStdEncoding.EncodeToString(b)
}
