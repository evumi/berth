package routing

import (
	"bytes"
	"reflect"
	"strings"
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
							ForwardingTimeouts:  forwardingTimeouts{DialTimeout: "3s", IdleConnTimeout: "4s"},
						},
						"berth-backends-grpc": {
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

func TestEncodeDocumentFastMergeKeyAndMultilineMapKeys(t *testing.T) {
	if isSafePlainYAML("<<") {
		t.Fatal(`isSafePlainYAML("<<") = true, want false`)
	}
	d := doc{
		HTTP: httpConf{
			Routers: map[string]router{
				"router\nkey": {
					EntryPoints: []string{"web"},
					Rule:        "Host(`example.com`)",
					Service:     "svc\nmultiline",
				},
			},
			Middlewares: map[string]middleware{
				"mw\nempty": {},
				"mw-edge": {
					Headers: &headersMW{
						CustomResponseHeaders: map[string]string{
							"<<":           "<<",
							"MergeVal":     "<<",
							"line1\nline2": "val-nl",
							"cr\rkey":      "val-cr",
							"crlf\r\nkey":  "val-crlf",
							"quote\"\nkey": "val-quote-nl",
						},
					},
				},
			},
			Services: map[string]service{
				"svc\nempty": {},
				"svc\nmultiline": {
					LoadBalancer: &loadBalancer{
						Servers: []server{{URL: "http://10.0.0.2:8080"}},
					},
				},
			},
		},
	}

	fast, err := encodeDocumentFast(d)
	if err != nil {
		t.Fatalf("encodeDocumentFast: %v", err)
	}
	s := string(fast)
	// Every multiline map key must be emitted inline double-quoted (never as a `|-` block literal key).
	for _, want := range []string{
		`"router\nkey":`,
		`"mw\nempty": {}`,
		`"svc\nempty": {}`,
		`"svc\nmultiline":`,
		`"line1\nline2": val-nl`,
		`"cr\rkey": val-cr`,
		`"crlf\r\nkey": val-crlf`,
		`"quote\"\nkey": val-quote-nl`,
		`"<<": "<<"`,
		`MergeVal: "<<"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing expected encoded entry %q in:\n%s", want, s)
		}
	}

	// Must parse cleanly via yaml.v3 into the exact same doc struct as original and as yaml.v3's own output.
	var gotDoc doc
	if err := yaml.Unmarshal(fast, &gotDoc); err != nil {
		t.Fatalf("yaml.Unmarshal(fast) failed: %v\n%s", err, s)
	}
	if !reflect.DeepEqual(gotDoc, d) {
		t.Fatalf("decoded fast doc mismatch:\n got: %#v\nwant: %#v", gotDoc, d)
	}

	// Also confirm yaml.v3 decoding into generic map[string]any preserves literal "<<" key (not YAML merge).
	var generic map[string]any
	if err := yaml.Unmarshal(fast, &generic); err != nil {
		t.Fatalf("yaml.Unmarshal(fast) into generic map failed: %v\n%s", err, s)
	}
	hdrs := generic["http"].(map[string]any)["middlewares"].(map[string]any)["mw-edge"].(map[string]any)["headers"].(map[string]any)["customResponseHeaders"].(map[string]any)
	if hdrs["<<"] != "<<" {
		t.Fatalf("generic map lost literal << key: %#v", hdrs)
	}
	if hdrs["line1\nline2"] != "val-nl" || hdrs["cr\rkey"] != "val-cr" {
		t.Fatalf("generic map decoded multiline keys wrong: %#v", hdrs)
	}
}

func TestSpliceMarkerServiceEmptyHTTPWithTCPServices(t *testing.T) {
	d := doc{
		HTTP: httpConf{
			Routers:     map[string]router{},
			Middlewares: map[string]middleware{},
			Services:    map[string]service{},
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
	}
	encoded, err := encodeDocument(d)
	if err != nil {
		t.Fatalf("encodeDocument: %v", err)
	}
	marker := configMarkerPrefix + "0123456789abcdef"
	if spliced, ok := spliceMarkerService(encoded, d.HTTP.Services, marker); ok {
		t.Fatalf("spliceMarkerService must not splice when http.services is empty (would hit tcp.services):\n%s", spliced)
	}

	// Even if a caller passed a non-empty services map against a doc whose only `\n  services:\n`
	// is inside tcp:, restricting to the http: block still rejects the splice.
	if spliced, ok := spliceMarkerService(encoded, map[string]service{"z-svc": {}}, marker); ok {
		t.Fatalf("spliceMarkerService matched tcp.services instead of http.services:\n%s", spliced)
	}

	// Verify Render with TCP passthrough and no HTTP services places the marker in http.services only.
	rendered, err := Render(Input{}, Options{
		Passthrough: []Passthrough{{Name: "derp", Host: "derp.example.com", Backend: "127.0.0.1:3478"}},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var parsed doc
	if err := yaml.Unmarshal(rendered.YAML, &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal rendered doc: %v\n%s", err, rendered.YAML)
	}
	wantMarker := configMarkerPrefix + rendered.Hash
	if _, ok := parsed.HTTP.Services[wantMarker]; !ok {
		t.Fatalf("marker %q missing from http.services:\n%s", wantMarker, rendered.YAML)
	}
	if parsed.TCP == nil {
		t.Fatalf("expected tcp section in rendered doc:\n%s", rendered.YAML)
	}
	if _, leaked := parsed.TCP.Services[wantMarker]; leaked {
		t.Fatalf("marker %q leaked into tcp.services:\n%s", wantMarker, rendered.YAML)
	}
}
