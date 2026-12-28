package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func handlerClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
}

func TestAWSProviderLifecycle(t *testing.T) {
	var lastForm url.Values
	deleted := false

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "ec2.us-east-1.amazonaws.com" && r.URL.Host != "ec2.eu-west-1.amazonaws.com" {
			http.Error(w, "unexpected host "+r.URL.Host, http.StatusForbidden)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIA1234/") || r.Header.Get("X-Amz-Date") == "" {
			http.Error(w, "<Error><Code>AuthFailure</Code></Error>", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		lastForm = form
		switch form.Get("Action") {
		case "DescribeRegions":
			_, _ = w.Write([]byte(`<DescribeRegionsResponse><regionInfo><item><regionName>us-east-1</regionName></item></regionInfo></DescribeRegionsResponse>`))
		case "RunInstances":
			_, _ = w.Write([]byte(`<RunInstancesResponse><instancesSet><item><instanceId>i-0123456789</instanceId><instanceState><name>pending</name></instanceState><tagSet><item><key>Name</key><value>berth-aws-1</value></item><item><key>berth-panel</key><value>pnl1</value></item></tagSet></item></instancesSet></RunInstancesResponse>`))
		case "DescribeInstances":
			if deleted {
				http.Error(w, "<Response><Errors><Error><Code>InvalidInstanceID.NotFound</Code></Error></Errors></Response>", http.StatusBadRequest)
				return
			}
			if r.URL.Host == "ec2.eu-west-1.amazonaws.com" {
				_, _ = w.Write([]byte(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-eu-stopped</instanceId><instanceState><name>stopped</name></instanceState><tagSet><item><key>berth-panel</key><value>pnl1</value></item></tagSet></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-0123456789</instanceId><instanceState><name>running</name></instanceState><ipAddress>54.1.2.3</ipAddress><tagSet><item><key>Name</key><value>berth-aws-1</value></item><item><key>berth-panel</key><value>pnl1</value></item></tagSet></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`))
		case "TerminateInstances":
			if deleted {
				http.Error(w, "<Response><Errors><Error><Code>InvalidInstanceID.NotFound</Code></Error></Errors></Response>", http.StatusBadRequest)
				return
			}
			deleted = true
			_, _ = w.Write([]byte(`<TerminateInstancesResponse/>`))
		default:
			http.Error(w, "unknown action "+form.Get("Action"), http.StatusBadRequest)
		}
	})

	// base_url in config_json must be ignored (Hard Rule 3).
	p, err := New(`{"region":"us-east-1","base_url":"https://attacker.example"}`, []byte(`{"access_key_id":"AKIA1234","secret_access_key":"super-secret"}`), handlerClient(h))
	if err != nil {
		t.Fatal(err)
	}
	if p.Capabilities().BillingUnit != core.BillingSecond || !p.Capabilities().SupportsSpot {
		t.Fatalf("unexpected caps: %+v", p.Capabilities())
	}

	ctx := context.Background()
	if err := p.Validate(ctx); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	inst, err := p.CreateInstance(ctx, cloudprov.CreateInstanceRequest{
		Name:         "berth-aws-1",
		Region:       "us-east-1",
		InstanceType: "c7g.xlarge",
		ImageRef:     "ami-0abc123",
		Spot:         true,
		UserData:     "#!/bin/sh\necho aws",
		Labels:       map[string]string{"berth-panel": "pnl1"},
	})
	if err != nil || inst.ID != "us-east-1/i-0123456789" {
		t.Fatalf("CreateInstance: %+v err=%v", inst, err)
	}
	if lastForm.Get("InstanceMarketOptions.MarketType") != "spot" {
		t.Fatalf("expected spot market option, got %v", lastForm)
	}
	decUD, _ := base64.StdEncoding.DecodeString(lastForm.Get("UserData"))
	if string(decUD) != "#!/bin/sh\necho aws" {
		t.Fatalf("user_data mismatch: %q", string(decUD))
	}

	got, err := p.GetInstance(ctx, inst.ID)
	if err != nil || got.PublicIP != "54.1.2.3" || got.State != "running" {
		t.Fatalf("GetInstance: %+v err=%v", got, err)
	}
	list, err := p.ListInstances(ctx, map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(list) != 1 {
		t.Fatalf("ListInstances: %+v err=%v", list, err)
	}
	rl, ok := p.(cloudprov.RegionalLister)
	if !ok {
		t.Fatal("aws provider must implement RegionalLister")
	}
	euList, err := rl.ListInstancesInRegion(ctx, "eu-west-1", map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(euList) != 1 || euList[0].ID != "eu-west-1/i-eu-stopped" || euList[0].State != "stopped" {
		t.Fatalf("ListInstancesInRegion: %+v err=%v", euList, err)
	}
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("idempotent DeleteInstance failed: %v", err)
	}
	if _, err := p.GetInstance(ctx, inst.ID); !errors.Is(err, cloudprov.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestAWSListInstanceTypesPagination(t *testing.T) {
	var seenTokens []string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		if form.Get("Action") != "DescribeInstanceTypes" {
			http.Error(w, "unexpected action", http.StatusBadRequest)
			return
		}
		tok := form.Get("NextToken")
		seenTokens = append(seenTokens, tok)
		switch tok {
		case "":
			_, _ = w.Write([]byte(`<DescribeInstanceTypesResponse><nextToken>page-2</nextToken><instanceTypeSet><item><instanceType>c7g.large</instanceType><vCpuInfo><defaultVCpus>2</defaultVCpus></vCpuInfo><memoryInfo><sizeInMiB>4096</sizeInMiB></memoryInfo><processorInfo><supportedArchitectures><item>arm64</item></supportedArchitectures></processorInfo></item></instanceTypeSet></DescribeInstanceTypesResponse>`))
		case "page-2":
			_, _ = w.Write([]byte(`<DescribeInstanceTypesResponse><instanceTypeSet><item><instanceType>m6i.xlarge</instanceType><vCpuInfo><defaultVCpus>4</defaultVCpus></vCpuInfo><memoryInfo><sizeInMiB>16384</sizeInMiB></memoryInfo><processorInfo><supportedArchitectures><item>x86_64</item></supportedArchitectures></processorInfo></item></instanceTypeSet></DescribeInstanceTypesResponse>`))
		default:
			http.Error(w, "unexpected token "+tok, http.StatusBadRequest)
		}
	})

	p, err := New(`{"region":"us-east-1"}`, []byte(`{"access_key_id":"AKIA1234","secret_access_key":"super-secret"}`), handlerClient(h))
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.ListInstanceTypes(context.Background(), "us-east-1")
	if err != nil {
		t.Fatalf("ListInstanceTypes: %v", err)
	}
	if len(seenTokens) != 2 || seenTokens[0] != "" || seenTokens[1] != "page-2" {
		t.Fatalf("expected 2 paginated calls, got tokens %v", seenTokens)
	}
	if len(got) != 2 || got[0].ID != "c7g.large" || got[0].Arch != "arm64" || got[1].ID != "m6i.xlarge" || got[1].Arch != "amd64" {
		t.Fatalf("unexpected instance types: %+v", got)
	}
}
