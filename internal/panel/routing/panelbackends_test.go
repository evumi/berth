package routing

import (
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A standby origin may be plain http only on a network the operator controls; everything
// else must be https, so a typo cannot send panel sessions over the internet in clear.
func TestValidPanelBackendsPlainHTTPOnlyOnOperatorNetworks(t *testing.T) {
	ok := []string{
		"http://127.0.0.1:7000", "http://[::1]:7000", "http://100.64.0.9:7000", "http://100.127.255.254:7000",
		"http://10.1.2.3:7000", "http://172.16.0.9:7000", "http://192.168.1.9:7000", "http://169.254.1.9:7000",
		"http://[fd7a:115c:a1e0::9]:7000", "http://[fe80::1]:7000", "http://[::ffff:10.0.0.9]:7000",
		"https://panel.example.com", "https://203.0.113.9:7000", "https://standby.example.com:7000",
	}
	for _, o := range ok {
		if _, err := ValidPanelBackends([]string{o}); err != nil {
			t.Errorf("%s rejected: %v", o, err)
		}
	}
	bad := []string{
		"http://panel.example.com", "http://standby.example.com:7000", "http://203.0.113.9:7000",
		"http://100.128.0.1:7000", "http://[2001:db8::9]:7000", "http://8.8.8.8",
	}
	for _, o := range bad {
		_, err := ValidPanelBackends([]string{o})
		if err == nil {
			t.Errorf("%s accepted", o)
			continue
		}
		if !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: %v does not wrap ErrInvalid", o, err)
		}
	}
}
