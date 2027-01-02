package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Where the address of a request's client comes from, and whether it is a visitor's at all.
const (
	WAFSourceDirect     = "direct"     // the address that connected
	WAFSourceCloudflare = "cloudflare" // CF-Connecting-IP of a verified Cloudflare peer
	WAFSourceForwarded  = "forwarded"  // the configured header of a trusted proxy
	WAFSourceGateway    = "gateway"    // signed by the service's own gateway
	WAFSourceShared     = "shared"     // an address many visitors share: a Cloudflare Worker, WARP
	WAFSourceProxy      = "proxy"      // the proxy itself: it named no visitor
)

// WAFSourceIdentifies reports whether an address of this source stands for one visitor. Only then
// may what it does count against it. An empty source is an older agent's.
func WAFSourceIdentifies(source string) bool {
	return source != WAFSourceShared && source != WAFSourceProxy
}

// cloudflareWorkers is what Cloudflare sends as CF-Connecting-IP for a Worker's request to another
// zone (2a06:98c0:3600::103): the same for every Worker of every customer.
var cloudflareWorkers = netip.MustParsePrefix("2a06:98c0:3600::/48")

// WAFCloudflareWorker reports whether a is the shared address of Cloudflare Workers.
func WAFCloudflareWorker(a netip.Addr) bool { return cloudflareWorkers.Contains(a.Unmap()) }

// Trusted gateways (docs/WAF.md "Trusted gateway"): a proxy the customer runs in front of a
// service, such as a Cloudflare Worker, tells the visitor's address in one signed header:
//
//	X-Berth-Gateway: k=<key id>,t=<unix seconds>,n=<nonce>,ip=<address>,v1=<hex HMAC-SHA256>
//
// The signature covers WAFGatewayMessage, so it cannot be used for another address, request or host.
const (
	WAFGatewayHeader = "X-Berth-Gateway"
	// WAFGatewayTolerance is how far the signature's time may be from the node's.
	WAFGatewayTolerance = time.Minute
	// WAFMaxGatewayKeys per service and environment: the old one and the new one of a rotation.
	WAFMaxGatewayKeys = 2
)

// WAFGatewayProfile is what the edge verifies a host's gateway with, over the mTLS stream.
type WAFGatewayProfile struct {
	Keys []WAFEventKey `json:"keys"`
}

// WAFGatewayClaim is a parsed header.
type WAFGatewayClaim struct {
	Key, Nonce, Signature string
	At                    int64
	IP                    netip.Addr
	ip                    string // as signed
}

var wafGatewayNonce = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// ParseWAFGateway reads a header. It says nothing about the signature.
func ParseWAFGateway(v string) (c WAFGatewayClaim, ok bool) {
	if len(v) > 512 {
		return c, false
	}
	seen := 0
	for part := range strings.SplitSeq(v, ",") {
		k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		bit := 0
		switch k {
		case "k":
			c.Key, bit = val, 1
		case "t":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return c, false
			}
			c.At, bit = n, 2
		case "n":
			c.Nonce, bit = val, 4
		case "ip":
			a, err := netip.ParseAddr(val)
			if err != nil || a.Zone() != "" {
				return c, false
			}
			c.IP, c.ip, bit = a.Unmap(), val, 8
		case "v1":
			c.Signature, bit = val, 16
		default:
			continue
		}
		if seen&bit != 0 {
			return c, false
		}
		seen |= bit
	}
	return c, seen == 31 && c.Key != "" && len(c.Key) <= 64 && len(c.Signature) == 64 && wafGatewayNonce.MatchString(c.Nonce)
}

// WAFGatewayMessage is what is signed. target is the path and query exactly as sent.
func WAFGatewayMessage(at int64, nonce, ip, method, host, target string) string {
	return strings.Join([]string{"berth-gateway-v1", strconv.FormatInt(at, 10), nonce, ip, method, strings.ToLower(host), target}, "\n")
}

// SignWAFGateway makes a header value.
func SignWAFGateway(k WAFEventKey, at time.Time, nonce, ip, method, host, target string) string {
	m := hmac.New(sha256.New, []byte(k.Secret))
	m.Write([]byte(WAFGatewayMessage(at.Unix(), nonce, ip, method, host, target)))
	return "k=" + k.ID + ",t=" + strconv.FormatInt(at.Unix(), 10) + ",n=" + nonce + ",ip=" + ip + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

// Verify checks the signature, in constant time. Age and reuse are the caller's.
func (c WAFGatewayClaim) Verify(secret []byte, method, host, target string) bool {
	got, err := hex.DecodeString(c.Signature)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(WAFGatewayMessage(c.At, c.Nonce, c.ip, method, host, target)))
	return hmac.Equal(got, m.Sum(nil))
}

var wafCorrelation = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// WAFCorrelationID is an ID from a request's own header, or "" when it is not in the form of one.
func WAFCorrelationID(v string) string {
	if wafCorrelation.MatchString(v) {
		return v
	}
	return ""
}

// WAFTraceID is the trace ID of a W3C traceparent header.
func WAFTraceID(traceparent string) string {
	if len(traceparent) < 55 || traceparent[2] != '-' || traceparent[35] != '-' {
		return ""
	}
	id := traceparent[3:35]
	if b, err := hex.DecodeString(id); err != nil || id != strings.ToLower(id) || strings.Trim(string(b), "\x00") == "" {
		return ""
	}
	return id
}

// ValidOrigin bounds what a node says about where an event came from.
func (e WAFEvent) ValidOrigin() bool {
	return len(e.Source) <= 16 && len(e.PeerIP) <= 64 && len(e.Route) <= 200 && len(e.ContentType) <= 130 &&
		(e.ClientRequestID == "" || WAFCorrelationID(e.ClientRequestID) != "") && (e.TraceID == "" || WAFCorrelationID(e.TraceID) != "")
}
