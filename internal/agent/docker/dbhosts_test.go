package docker

import (
	"net/netip"
	"strings"
	"testing"
)

func TestDatabaseExtraHosts(t *testing.T) {
	got := databaseExtraHosts([]string{
		"svc-pg.env-resources-prj.berth.internal:172.21.0.1",
		"SVC-PG.env-resources-prj.berth.internal:172.21.0.1", // duplicate, other case
		"svc-pg.env-resources-prj.berth.internal",            // unresolved: dropped
		"example.com:172.21.0.1",                             // not a berth.internal name
		"svc.env.berth.internal:127.0.0.1",                   // loopback: dropped
		"svc.env.berth.internal:fd00::1",                     // IPv6 is not used
		"svc.env.berth.internal:not-an-ip",
	})
	if strings.Join(got, ",") != "svc-pg.env-resources-prj.berth.internal:172.21.0.1" {
		t.Fatalf("extra hosts %v", got)
	}
	req := validReq()
	req.DatabaseHosts = []string{"svc-pg.env-resources-prj.berth.internal:172.21.0.1"}
	h := createOptions(req, netip.MustParseAddr("127.0.0.1"), "").HostConfig
	if len(h.ExtraHosts) != 1 || h.ExtraHosts[0] != "svc-pg.env-resources-prj.berth.internal:172.21.0.1" {
		t.Fatalf("host config extra hosts %v", h.ExtraHosts)
	}
	if h := createOptions(validReq(), netip.MustParseAddr("127.0.0.1"), "").HostConfig; len(h.ExtraHosts) != 0 {
		t.Fatalf("extra hosts without database hosts: %v", h.ExtraHosts)
	}
}

func TestDatabaseExtraHostsS3Gateway(t *testing.T) {
	got := databaseExtraHosts([]string{"s3.berth.invalid:172.21.0.1", "s3.example.com:172.21.0.1", "evil.berth.invalid:172.21.0.1"})
	if strings.Join(got, ",") != "s3.berth.invalid:172.21.0.1" {
		t.Fatalf("extra hosts %v", got)
	}
}
