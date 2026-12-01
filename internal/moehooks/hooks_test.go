package moehooks

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func runner(out string) Runner {
	return Runner{Execute: func(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(out), nil
	}}
}
func TestRequest(t *testing.T) {
	for _, raw := range []string{`{"action":"allow"}`, `{"action":"log"}`, `{"action":"block"}`, `{"action":"redirect","location":"/maintenance?next=ok"}`, `{"action":"respond","status":503,"body":"Try later","headers":{"Retry-After":"60"}}`} {
		if _, err := runner(raw).Request(context.Background(), "", RequestInput{}); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{`{"action":"allow","backend":"http://evil"}`, `{"action":"block","status":200}`, `{"action":"respond","status":200}`, `{"action":"respond","status":503,"headers":{"Set-Cookie":"x=y"}}`, `{"action":"respond","status":503,"headers":{"Retry-After":"-1"}}`, `{"action":"respond","status":503,"headers":{"Retry-After":"99999"}}`, `{"action":"allow","body":"hidden"}`, `null`, `{"action":"allow"} {}`, `{"action":"respond","status":503,"body":"` + strings.Repeat("x", 8193) + `"}`} {
		if _, err := runner(raw).Request(context.Background(), "", RequestInput{}); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, location := range []string{"//evil", "https://evil", "/\\evil", "/%2fevil", "/%252fevil", "/safe%0d%0aLocation:evil", "/safe\n", "/%5cevil", "/%"} {
		raw, _ := json.Marshal(RequestResult{Action: "redirect", Location: location})
		if _, err := runner(string(raw)).Request(context.Background(), "", RequestInput{}); err == nil {
			t.Fatalf("accepted redirect %q", location)
		}
	}
}
func TestDeploy(t *testing.T) {
	for _, raw := range []string{`{}`, `{"allow":null}`, `{"allow":"true"}`, `{"allow":true,"org":"other"}`, `{"allow":false,"reason":"secret-value"}`} {
		out, err := runner(raw).Deploy(context.Background(), "", DeployInput{})
		if err == nil || out.Allow {
			t.Fatalf("accepted %s", raw)
		}
	}
	out, err := runner(`{"allow":true}`).Deploy(context.Background(), "", DeployInput{})
	if err != nil || !out.Allow {
		t.Fatal(out, err)
	}
	out, err = runner(`{"allow":false,"reason":"approval_required"}`).Deploy(context.Background(), "", DeployInput{})
	if err != nil || out.Allow {
		t.Fatal(out, err)
	}
}
func TestConversion(t *testing.T) {
	for _, raw := range []string{`{"event":"deploy","ref":"refs/heads/main"}`, `{"event":"deploy","commit":"abcdef0123456789"}`, `{"event":"ignore"}`} {
		if _, err := runner(raw).Convert(context.Background(), "", ConvertInput{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{`{"event":"deploy"}`, `{"event":"delete","ref":"main"}`, `{"event":"deploy","ref":"https://token@host/repo"}`, `{"event":"deploy","commit":"not-a-sha"}`, `{"event":"deploy","ref":"main","service_id":"other"}`, `{"event":"ignore","ref":"main"}`} {
		if _, err := runner(raw).Convert(context.Background(), "", ConvertInput{}); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, ref := range []string{"../main", "a..b", "a.lock", "a//b", "a@{x}", "-main", "a b", "a\\b", "a\n"} {
		if gitRef(ref) {
			t.Fatalf("accepted ref %q", ref)
		}
	}
}
func TestNotification(t *testing.T) {
	out, err := runner(`{"title":"Done","message":"Hello\nWorld"}`).Notify(context.Background(), "", NotificationInput{})
	if err != nil || out.Title != "Done" {
		t.Fatal(out, err)
	}
	for _, raw := range []string{`{"title":"","message":"ok"}`, `{"title":"ok","message":"ok","url":"https://evil"}`, `{"title":"bad\nheader","message":"ok"}`, `{"title":"ok","message":"` + strings.Repeat("x", 8193) + `"}`} {
		if _, err := runner(raw).Notify(context.Background(), "", NotificationInput{}); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
func TestBoundedAndSanitized(t *testing.T) {
	r := Runner{Execute: func(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("SECRET")
	}}
	out, err := r.Deploy(context.Background(), "", DeployInput{})
	if out.Allow || err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal(out, err)
	}
	_, err = runner(`{"title":"`+strings.Repeat("x", 33<<10)+`","message":"ok"}`).Notify(context.Background(), "", NotificationInput{})
	if err == nil {
		t.Fatal("oversize accepted")
	}
	r = Runner{Execute: func(_ context.Context, kind, source string, in json.RawMessage) (json.RawMessage, error) {
		if kind != "webhook" || !strings.Contains(string(in), `"provider_field":"value"`) {
			t.Fatalf("payload missing: %s", in)
		}
		return json.RawMessage(`{"event":"deploy","ref":"main"}`), nil
	}}
	if _, err = r.Convert(context.Background(), "", ConvertInput{Payload: json.RawMessage(`{"provider_field":"value"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Convert(context.Background(), "", ConvertInput{Payload: json.RawMessage(`"` + strings.Repeat("x", 129<<10) + `"`)}); err == nil {
		t.Fatal("oversize input accepted")
	}
}

func TestOTelSampling(t *testing.T) {
	out, err := runner(`{"traces_sampler_ratio":1.7,"slow_threshold_ms":10,"store_normal_ratio":-0.5}`).OTelSampling(context.Background(), "", OTelSamplingInput{ServiceID: "svc_1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.TracesSamplerRatio == nil || *out.TracesSamplerRatio != 1.0 {
		t.Fatalf("traces_sampler_ratio = %v, want 1.0", out.TracesSamplerRatio)
	}
	if out.SlowThresholdMS == nil || *out.SlowThresholdMS != 50 {
		t.Fatalf("slow_threshold_ms = %v, want 50", out.SlowThresholdMS)
	}
	if out.StoreNormalRatio == nil || *out.StoreNormalRatio != 0.0 {
		t.Fatalf("store_normal_ratio = %v, want 0.0", out.StoreNormalRatio)
	}
	out2, err := runner(`{"slow_threshold_ms":999999}`).OTelSampling(context.Background(), "", OTelSamplingInput{})
	if err != nil || out2.SlowThresholdMS == nil || *out2.SlowThresholdMS != 60000 || out2.TracesSamplerRatio != nil {
		t.Fatalf("upper clamp: %+v %v", out2, err)
	}
	if _, err := runner(`{"traces_sampler_ratio":0.5,"unknown":true}`).OTelSampling(context.Background(), "", OTelSamplingInput{}); err == nil {
		t.Fatal("accepted unknown field")
	}
}

func TestOTelAlert(t *testing.T) {
	longTitle := "Err\r\n" + strings.Repeat("a", 300)
	longMsg := "line1\nline2\x00" + strings.Repeat("b", 5000)
	raw, _ := json.Marshal(map[string]any{
		"suppress": false,
		"severity": "warn",
		"title":    longTitle,
		"message":  longMsg,
		"tags":     map[string]string{"team\x07": "checkout\r\n" + strings.Repeat("c", 300)},
	})
	out, err := runner(string(raw)).OTelAlert(context.Background(), "", OTelAlertInput{Event: "service.otel_error_rate"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Severity != "warning" || len(out.Title) != 256 || strings.ContainsAny(out.Title, "\r\n") {
		t.Fatalf("title/severity = %q / %q (%d)", out.Severity, out.Title, len(out.Title))
	}
	if len(out.Message) != 4096 || strings.ContainsRune(out.Message, 0) || !strings.Contains(out.Message, "\n") {
		t.Fatalf("message len=%d", len(out.Message))
	}
	if out.Tags["team"] == "" || len(out.Tags["team"]) != 256 || strings.ContainsAny(out.Tags["team"], "\r\n") {
		t.Fatalf("tags = %+v", out.Tags)
	}
	for _, bad := range []string{
		`{"severity":"fatal"}`,
		`{"tags":{"\u0000":"x"}}`,
		`{"extra":1}`,
	} {
		if _, err := runner(bad).OTelAlert(context.Background(), "", OTelAlertInput{}); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestOTelErrorGroup(t *testing.T) {
	out, err := runner(`{"fingerprint":"db-timeout-users","label":"Users DB timeout"}`).OTelErrorGroup(context.Background(), "", OTelErrorGroupInput{Service: "api"})
	if err != nil || out.Fingerprint != "db-timeout-users" || out.Label != "Users DB timeout" {
		t.Fatalf("got %+v %v", out, err)
	}
	for _, bad := range []string{
		`{}`,
		`{"fingerprint":""}`,
		`{"fingerprint":"bad\nfp"}`,
		`{"fingerprint":"` + strings.Repeat("x", 129) + `"}`,
		`{"fingerprint":"ok","label":"bad\rlabel"}`,
		`{"fingerprint":"ok","label":"` + strings.Repeat("y", 129) + `"}`,
		`{"fingerprint":"ok","extra":true}`,
	} {
		if _, err := runner(bad).OTelErrorGroup(context.Background(), "", OTelErrorGroupInput{}); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
