package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestAnalyticsAuthTxConsume(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	sys := db.System()
	now := time.Now()

	tests := []struct {
		name    string
		expires time.Time
		consume []time.Time
		wantErr []bool
	}{
		{"once", now.Add(time.Minute), []time.Time{now, now}, []bool{false, true}},
		{"expired", now.Add(-time.Second), []time.Time{now}, []bool{true}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hash := []byte{byte(i), 1, 2, 3}
			must(t, sys.CreateAnalyticsAuthTx(ctx, &core.AnalyticsAuthTx{StateHash: hash, OrgID: a.org.ID, UserID: a.user.ID,
				ServiceID: a.service.ID, EnvironmentID: a.prod.ID, ProviderID: "anp_none", PKCECipher: []byte("c"), PKCENonce: []byte("n"),
				Timezone: "Asia/Shanghai", ExpiresAt: tc.expires}))
			for j, at := range tc.consume {
				x, err := sys.ConsumeAnalyticsAuthTx(ctx, hash, at)
				if tc.wantErr[j] {
					if !errors.Is(err, core.ErrNotFound) {
						t.Fatalf("consume %d: want ErrNotFound, got %v", j, err)
					}
					continue
				}
				must(t, err)
				if x.OrgID != a.org.ID || x.ServiceID != a.service.ID || x.Timezone != "Asia/Shanghai" {
					t.Fatalf("consume %d returned wrong tx: %+v", j, x)
				}
			}
		})
	}
}

func TestAnalyticsConnectionRegrantKeepsRow(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	p := &core.AnalyticsProvider{ID: "anp_r", Kind: core.AnalyticsManaged, AppURL: "https://r.evumi.test", InstanceID: "inst_r",
		Name: "r", ClientID: "c", ClientAuth: "private_key_jwt", Status: core.AnalyticsProviderActive}
	must(t, os.UpsertAnalyticsProvider(ctx, p))

	c1 := &core.AnalyticsConnection{ID: "anc_1", ProviderID: p.ID, GrantID: "g", TeamID: "t1", Status: core.AnalyticsConnectionActive}
	must(t, os.UpsertAnalyticsConnection(ctx, c1))
	c2 := &core.AnalyticsConnection{ID: "anc_2", ProviderID: p.ID, GrantID: "g", TeamID: "t2", Status: core.AnalyticsConnectionActive}
	must(t, os.UpsertAnalyticsConnection(ctx, c2))

	if c2.ID != c1.ID {
		t.Fatalf("re-grant made a new row: %s != %s", c2.ID, c1.ID)
	}
	if !c2.CreatedAt.Equal(c1.CreatedAt) {
		t.Fatalf("re-grant changed created_at")
	}
	list, err := os.AnalyticsConnections(ctx)
	must(t, err)
	if len(list) != 1 || list[0].TeamID != "t2" {
		t.Fatalf("connections after re-grant: %+v", list)
	}
}

func TestAnalyticsBindingProductionOnly(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)

	err := os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_p", ServiceID: a.service.ID, EnvironmentID: a.preview.ID, CollectionMode: core.AnalyticsCollectionSelf})
	if !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("preview binding: want ErrInvalid, got %v", err)
	}
}

func TestAnalyticsBindingUpsertKeepsID(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)

	b1 := &core.AnalyticsBinding{ID: "anb_1", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, CollectionMode: core.AnalyticsCollectionOff, UpdatedAt: time.Now()}
	must(t, os.PutAnalyticsBinding(ctx, b1))
	b2 := &core.AnalyticsBinding{ID: "anb_2", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, SiteTimezone: "Asia/Shanghai", CollectionMode: core.AnalyticsCollectionSelf, UpdatedAt: time.Now()}
	must(t, os.PutAnalyticsBinding(ctx, b2))

	if b2.ID != b1.ID {
		t.Fatalf("binding upsert made a new row: %s != %s", b2.ID, b1.ID)
	}
	got, err := os.AnalyticsBinding(ctx, a.service.ID, a.prod.ID)
	must(t, err)
	if got.CollectionMode != core.AnalyticsCollectionSelf || got.SiteTimezone != "Asia/Shanghai" {
		t.Fatalf("binding not updated: %+v", got)
	}
}

func TestAnalyticsProviderExternalUpsertCannotTakeOver(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	managed := &core.AnalyticsProvider{ID: "anp_m", Kind: core.AnalyticsManaged, AppURL: "https://m.evumi.test", InstanceID: "inst_m",
		Name: "m", ClientID: "berth-m", ClientAuth: "private_key_jwt", MetadataJSON: `{"token_endpoint":"https://m.evumi.test/t"}`,
		Status: core.AnalyticsProviderActive}
	must(t, os.UpsertAnalyticsProvider(ctx, managed))
	external := &core.AnalyticsProvider{ID: "anp_e", Kind: core.AnalyticsExternal, AppURL: "https://e.evumi.test", InstanceID: "inst_e",
		Name: "e", ClientID: "cli_e", ClientAuth: "client_secret_basic", Status: core.AnalyticsProviderActive}
	must(t, os.UpsertAnalyticsProvider(ctx, external))

	tests := []struct {
		name       string
		instance   string
		appURL     string
		wantErr    error
		wantID     string
		wantClient string
	}{
		{"managed instance from another address", "inst_m", "https://evil.example", core.ErrConflict, "anp_m", "berth-m"},
		{"managed instance at its own address", "inst_m", "https://m.evumi.test", core.ErrConflict, "anp_m", "berth-m"},
		{"external instance from another address", "inst_e", "https://evil.example", core.ErrConflict, "anp_e", "cli_e"},
		{"external instance at its address", "inst_e", "https://e.evumi.test", nil, "anp_e", "cli_attacker"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &core.AnalyticsProvider{ID: "anp_new", Kind: core.AnalyticsExternal, AppURL: tc.appURL, InstanceID: tc.instance,
				Name: "x", ClientID: "cli_attacker", ClientAuth: "client_secret_basic", MetadataJSON: `{"token_endpoint":"https://evil.example/t"}`,
				Status: core.AnalyticsProviderActive}
			err := os.UpsertAnalyticsProvider(ctx, p)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			got, err := os.AnalyticsProvider(ctx, tc.wantID)
			must(t, err)
			if got.ClientID != tc.wantClient {
				t.Fatalf("client_id = %q, want %q", got.ClientID, tc.wantClient)
			}
			if tc.wantErr != nil && (got.AppURL == tc.appURL && tc.appURL == "https://evil.example") {
				t.Fatalf("row rewritten: %+v", got)
			}
		})
	}
	got, err := os.AnalyticsProvider(ctx, "anp_m")
	must(t, err)
	if got.Kind != core.AnalyticsManaged || got.AppURL != managed.AppURL || got.MetadataJSON != managed.MetadataJSON {
		t.Fatalf("managed row changed: %+v", got)
	}
}

func TestDeleteAnalyticsConnectionStopsCollection(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	os := db.Org(a.org.ID)
	p := &core.AnalyticsProvider{ID: "anp_d", Kind: core.AnalyticsManaged, AppURL: "https://d.evumi.test", InstanceID: "inst_d",
		Name: "d", ClientID: "c", ClientAuth: "private_key_jwt", Status: core.AnalyticsProviderActive}
	must(t, os.UpsertAnalyticsProvider(ctx, p))
	c := &core.AnalyticsConnection{ID: "anc_d", ProviderID: p.ID, GrantID: "g", TeamID: "t", Status: core.AnalyticsConnectionActive}
	must(t, os.UpsertAnalyticsConnection(ctx, c))
	must(t, os.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_d", ServiceID: a.service.ID, EnvironmentID: a.prod.ID,
		ConnectionID: c.ID, SiteID: "site", CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active", UpdatedAt: time.Now()}))

	must(t, os.DeleteAnalyticsConnection(ctx, c.ID))
	got, err := os.AnalyticsBinding(ctx, a.service.ID, a.prod.ID)
	must(t, err)
	if got.ConnectionID != "" || got.CollectionMode != core.AnalyticsCollectionOff || got.CollectionState != "idle" {
		t.Fatalf("binding after delete: %+v, want unlinked with collection off", got)
	}
}
