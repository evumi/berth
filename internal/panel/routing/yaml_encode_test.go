package routing

import (
	"bytes"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestEncodeDocumentFastMatchesYAMLv3(t *testing.T) {
	f := false
	tr := true
	cases := []struct {
		name string
		doc  doc
	}{
		{
			name: "empty",
			doc: doc{
				HTTP: httpConf{
					Routers:     map[string]router{},
					Middlewares: map[string]middleware{},
					Services:    map[string]service{},
				},
			},
		},
		{
			name: "all_fields_and_edge_scalars",
			doc: doc{
				HTTP: httpConf{
					Routers: map[string]router{
						"r-plain": {
							EntryPoints: []string{"web", "websecure"},
							Rule:        "Host(`app.example.com`) && (Method(`GET`) || Method(`HEAD`))",
							Priority:    1073741824,
							Middlewares: []string{"mw-a", "mw-b"},
							Service:     "noop@internal",
							TLS:         &struct{}{},
						},
						"r-empty-slices": {
							EntryPoints: nil,
							Rule:        "PathPrefix(`/`)",
							Service:     "berth-panel",
						},
					},
					Middlewares: map[string]middleware{
						"mw-empty": {},
						"mw-all": {
							RedirectScheme: &redirectScheme{Scheme: "https", Permanent: true},
							Headers: &headersMW{
								CustomResponseHeaders: map[string]string{
									"Empty":       "",
									"ColonEnd":    "a1b2c3d4::",
									"ColonMid":    "a1b2c3d4::dep_1",
									"ColonSpace":  "a: b",
									"BoolWord":    "true",
									"NullWord":    "null",
									"Digits":      "502",
									"Duration":    "100ms",
									"Quote":       `has "quotes" and 'single'`,
									"Newline":     "line1\nline2",
									"HashSpace":   "foo #bar",
									"Unicode":     "café",
									"LeadingDash": "-foo",
									"Sexagesimal": "12:34",
								},
							},
							ReplacePath: &replacePathMW{Path: "/_berth/error/404"},
							Errors:      &errorsMW{Status: []string{"502", "504"}, Service: "berth-panel", Query: "/_berth/error/{status}"},
							Retry:       &retryMW{Attempts: 2, InitialInterval: "100ms"},
							Compress: &compressMW{
								Encodings:            []string{"zstd", "br", "gzip"},
								MinResponseBodyBytes: 1024,
								ExcludedContentTypes: []string{"text/event-stream", "application/grpc"},
							},
						},
					},
					Services: map[string]service{
						"svc-empty": {},
						"svc-lb": {
							LoadBalancer: &loadBalancer{
								Servers:        []server{{URL: "http://10.0.0.1:8080"}, {URL: "${BERTH_EDGE_URL}"}},
								PassHostHeader: true,
								HealthCheck: &healthCheck{
									Mode:            "grpc",
									Path:            "/healthz",
									Interval:        "10s",
									Timeout:         "3s",
									Hostname:        "app.example.com",
									FollowRedirects: &f,
									Headers:         map[string]string{"User-Agent": "berth-health/1"},
								},
								ServersTransport: "berth-backends",
							},
						},
						"svc-lb-empty": {
							LoadBalancer: &loadBalancer{
								PassHostHeader: false,
								HealthCheck: &healthCheck{
									Path:            "/",
									Interval:        "15s",
									Timeout:         "2s",
									FollowRedirects: &tr,
								},
							},
						},
						"svc-weighted": {
							Weighted: &weighted{
								Services:    []weightedRef{{Name: "svc-a", Weight: 90}, {Name: "svc-b", Weight: 10}},
								HealthCheck: &struct{}{},
							},
						},
						"svc-failover": {
							Failover: &failover{
								Service:     "svc-near",
								Fallback:    "svc-far",
								HealthCheck: &struct{}{},
							},
						},
					},
					ServersTransports: map[string]serversTransport{
						"berth-backends": {
							MaxIdleConnsPerHost: 256,
							ForwardingTimeouts:  forwardingTimeouts{DialTimeout: "3s"},
						},
					},
				},
				TCP: &tcpConf{
					Routers: map[string]tcpRouter{
						"berth-derp": {
							EntryPoints: []string{"websecure"},
							Rule:        "HostSNI(`derp.example.com`)",
							Service:     "berth-derp",
							TLS:         tcpTLS{Passthrough: true},
						},
					},
					Services: map[string]tcpService{
						"berth-derp": {
							LoadBalancer: tcpLB{Servers: []tcpServer{{Address: "127.0.0.1:3478"}}},
						},
					},
				},
				TLS: &tlsConf{
					Certificates: []certRef{
						{CertFile: "${BERTH_CERT_DIR}/crt_a.crt", KeyFile: "${BERTH_CERT_DIR}/crt_a.key"},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fast, err := encodeDocumentFast(tc.doc)
			if err != nil {
				t.Fatalf("encodeDocumentFast: %v", err)
			}
			var refBuf bytes.Buffer
			enc := yaml.NewEncoder(&refBuf)
			enc.SetIndent(2)
			if err := enc.Encode(tc.doc); err != nil {
				t.Fatalf("yaml.v3 encode: %v", err)
			}
			if err := enc.Close(); err != nil {
				t.Fatalf("yaml.v3 close: %v", err)
			}
			if !bytes.Equal(fast, refBuf.Bytes()) {
				t.Fatalf("mismatch against yaml.v3:\n--- fast ---\n%s\n--- yaml.v3 ---\n%s", fast, refBuf.Bytes())
			}
		})
	}
}
