package core

import "testing"

func TestParseWAFBlock(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7": "203.0.113.7", " 203.0.113.9/24 ": "203.0.113.0/24", "2001:DB8::1": "2001:db8::1", "2001:db8::1/64": "2001:db8::/64", "::ffff:203.0.113.7": "203.0.113.7",
		"": "", "shop.example": "", "203.0.113.7:80": "", "203.0.0.0/15": "", "2001::/31": "", "0.0.0.0/0": "", "::/0": "",
		"10.1.2.3": "", "127.0.0.1": "", "169.254.169.254": "", "100.64.1.1": "", "192.168.0.0/16": "", "fe80::1": "", "fd00::1": "", "224.0.0.1": "", "fe80::1%en0": "", "64:ff9b::/64": "",
	} {
		p, err := ParseWAFBlock(in)
		if got := ""; err == nil {
			got = WAFClientText(p)
			if got != want {
				t.Errorf("%q = %q, want %q", in, got, want)
			}
		} else if want != "" {
			t.Errorf("%q: %v", in, err)
		}
	}
}

// The SSRF rules record by default, and the default leaves profile IDs as they were: an upgrade
// neither refuses anything new nor recompiles the rule set of a project for it.
func TestSSRFSetting(t *testing.T) {
	p, s := DefaultWAFPlatform(), DefaultWAFSettings()
	p.Enabled, s.Production.Enabled = true, true
	base := EffectiveWAF(p, s, EnvProduction, nil)
	if base.SSRF != "" || base.SSRFMode() != WAFSSRFLog {
		t.Fatalf("default = %q", base.SSRF)
	}
	s.Production.SSRF = WAFSSRFLog
	if x := EffectiveWAF(p, s, EnvProduction, nil); x.ID != base.ID {
		t.Error("log has another ID than the default")
	}
	s.Production.SSRF = WAFSSRFBlock
	if x := EffectiveWAF(p, s, EnvProduction, nil); x.ID == base.ID || x.SSRF != WAFSSRFBlock || x.Validate() != nil {
		t.Errorf("%+v", x)
	}
	s.Production.SSRF = "deny"
	if s.Validate() == nil {
		t.Error("an unknown mode is valid")
	}
}
