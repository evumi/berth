package core

import (
	"errors"
	"testing"
)

func TestNormalizeTelemetryPlatform(t *testing.T) {
	def, err := NormalizeTelemetryPlatform(TelemetryPlatform{})
	if err != nil {
		t.Fatalf("empty defaults: %v", err)
	}
	if def.EdgeHotDays != 30 || def.EdgeWarmDays != 365 || def.OTelWarmDays != 365 || def.MetricsWarmDays != 365 || def.WAFWarmDays != 365 {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	if def.ColdArchive.Mode != ColdArchiveModeOff || def.ColdArchive.Encryption != ColdArchiveEncEncrypted || def.ColdArchive.RetentionDays != 365 {
		t.Fatalf("unexpected cold defaults: %+v", def.ColdArchive)
	}

	// Maximum 3-year (1095d) values are valid.
	maxCfg := def
	maxCfg.EdgeHotDays = 90
	maxCfg.EdgeWarmDays = 1095
	maxCfg.Metrics1hDays = 90
	maxCfg.MetricsWarmDays = 1095
	maxCfg.OTelWarmDays = 1095
	maxCfg.WAFWarmDays = 1095
	maxCfg.ColdArchive.Mode = ColdArchiveModeS3
	maxCfg.ColdArchive.RetentionDays = 1095
	maxCfg.ColdArchive.S3 = TelemetryColdS3Config{
		Endpoint: "https://r2.example.com",
		Bucket:   "berth-archive",
		Prefix:   "/cold/",
	}
	got, err := NormalizeTelemetryPlatform(maxCfg)
	if err != nil {
		t.Fatalf("3-year max config failed: %v", err)
	}
	if got.ColdArchive.S3.Prefix != "cold" {
		t.Fatalf("prefix not trimmed: %q", got.ColdArchive.S3.Prefix)
	}

	cases := []struct {
		name string
		mod  func(*TelemetryPlatform)
	}{
		{"edge hot too low", func(p *TelemetryPlatform) { p.EdgeHotDays = 6 }},
		{"edge hot too high", func(p *TelemetryPlatform) { p.EdgeHotDays = 91 }},
		{"edge warm > 3y", func(p *TelemetryPlatform) { p.EdgeWarmDays = 1096 }},
		{"edge warm < edge hot", func(p *TelemetryPlatform) { p.EdgeHotDays = 60; p.EdgeWarmDays = 30 }},
		{"otel warm > 3y", func(p *TelemetryPlatform) { p.OTelWarmDays = 1096 }},
		{"metrics warm < 30", func(p *TelemetryPlatform) { p.MetricsWarmDays = 10 }},
		{"waf warm > 3y", func(p *TelemetryPlatform) { p.WAFWarmDays = 2000 }},
		{"cold mode invalid", func(p *TelemetryPlatform) { p.ColdArchive.Mode = "ftp" }},
		{"cold retention < 90", func(p *TelemetryPlatform) { p.ColdArchive.RetentionDays = 30 }},
		{"cold retention > 3y", func(p *TelemetryPlatform) { p.ColdArchive.RetentionDays = 1096 }},
		{"cold dataset unknown", func(p *TelemetryPlatform) { p.ColdArchive.Datasets = []string{"unknown"} }},
		{"cold s3 missing bucket", func(p *TelemetryPlatform) { p.ColdArchive.Mode = ColdArchiveModeS3; p.ColdArchive.S3.Endpoint = "https://s3.example.com" }},
		{"cold s3 http without allow", func(p *TelemetryPlatform) {
			p.ColdArchive.Mode = ColdArchiveModeS3
			p.ColdArchive.S3 = TelemetryColdS3Config{Endpoint: "http://127.0.0.1:9000", Bucket: "b"}
		}},
		{"cold s3 prefix traversal", func(p *TelemetryPlatform) { p.ColdArchive.S3.Prefix = "../escape" }},
		{"cold s3 invalid bucket", func(p *TelemetryPlatform) { p.ColdArchive.S3.Bucket = "bad/bucket?x=1" }},
		{"cold s3 invalid region", func(p *TelemetryPlatform) { p.ColdArchive.S3.Region = "us-east-1/evil" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultTelemetryPlatform()
			tc.mod(&c)
			_, err := NormalizeTelemetryPlatform(c)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("expected ErrInvalid, got %v", err)
			}
		})
	}
}
