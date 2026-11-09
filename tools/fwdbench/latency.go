package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"slices"
	"time"

	"github.com/evumi/berth/tools/fwdbench/lab"
)

// latencyResult is one latency run, in microseconds.
type latencyResult struct {
	TCPP50   float64 `json:"tcp_p50_us"`   // TCP handshake (completes at the first proxy)
	TCPP99   float64 `json:"tcp_p99_us"`   //
	ReadyP50 float64 `json:"ready_p50_us"` // handshake + AUTH reply (the whole path is up)
	ReadyP99 float64 `json:"ready_p99_us"` //
	PingP50  float64 `json:"ping_p50_us"`  // PING round trip on one connection, sequential
	PingP99  float64 `json:"ping_p99_us"`  //
}

// latencyCmd measures connection set-up and PING round trips to one address.
func latencyCmd(args []string) error {
	fs := flag.NewFlagSet("latency", flag.ExitOnError)
	addr := fs.String("addr", "", "host:port")
	connects := fs.Int("connects", 1000, "connections to open and close one after another")
	pings := fs.Int("pings", 10000, "sequential PINGs on one connection")
	_ = fs.Parse(args)
	pw := os.Getenv("FWDBENCH_PASSWORD")
	ctx := context.Background()
	var tcp, ready, ping []time.Duration
	d := net.Dialer{Timeout: 5 * time.Second}
	for i := 0; i < *connects; i++ {
		t0 := time.Now()
		c, err := d.DialContext(ctx, "tcp", *addr)
		if err != nil {
			return err
		}
		t1 := time.Now()
		rc := lab.NewConn(c)
		_ = c.SetDeadline(t0.Add(5 * time.Second))
		v, err := rc.Do("AUTH", pw)
		if err == nil {
			err = v.Err()
		}
		t2 := time.Now()
		_ = c.Close()
		if err != nil {
			return fmt.Errorf("connect %d: %w", i, err)
		}
		tcp, ready = append(tcp, t1.Sub(t0)), append(ready, t2.Sub(t0))
	}
	c, err := lab.DialAuth(ctx, *addr, pw, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	for i := 0; i < *pings+200; i++ {
		t0 := time.Now()
		v, err := c.Do("PING")
		if err != nil || v.Str != "PONG" {
			return fmt.Errorf("PING: %v %+v", err, v)
		}
		if i >= 200 { // warm-up
			ping = append(ping, time.Since(t0))
		}
	}
	r := latencyResult{
		TCPP50: pct(tcp, 50), TCPP99: pct(tcp, 99),
		ReadyP50: pct(ready, 50), ReadyP99: pct(ready, 99),
		PingP50: pct(ping, 50), PingP99: pct(ping, 99),
	}
	return json.NewEncoder(os.Stdout).Encode(r)
}

// pct is the p-th percentile (nearest rank) in microseconds.
func pct(ds []time.Duration, p float64) float64 {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	i := int(float64(len(s))*p/100+0.5) - 1
	i = max(0, min(len(s)-1, i))
	return float64(s[i].Nanoseconds()) / 1e3
}
