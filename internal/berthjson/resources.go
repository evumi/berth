package berthjson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/queues"
)

// Queue uses the queue API's fields. A push consumer defaults to the deploying service;
// "self" explicitly selects it; other consumer IDs are rejected for portability.
type Queue struct {
	Name              string `json:"name"`
	Mode              string `json:"mode"`
	ConsumerServiceID string `json:"consumer_service_id,omitempty"`
	Path              string `json:"path,omitempty"`
	MaxBatchSize      int    `json:"max_batch_size"`
	MaxBatchTimeout   int    `json:"max_batch_timeout"`
	Concurrency       int    `json:"concurrency"`
	MaxAttempts       int    `json:"max_attempts"`
	TimeoutSeconds    int    `json:"timeout_seconds"`
	RetentionSeconds  int    `json:"retention_seconds"`
}

// Bucket is an environment-local bucket bound to the deploying service. The physical
// S3 name includes an environment suffix. The current binding API permits one per service.
type Bucket struct {
	Name       string `json:"name"`
	Permission string `json:"permission"`
}

func (c *Config) HasResources() bool {
	return c != nil && (len(c.Capabilities)+len(c.Queues)+len(c.Buckets) > 0)
}

func strictResource(raw json.RawMessage, out any, field string) error {
	if isNull(raw) {
		return ferr(field, "must not be null")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return ferr(field, "%s", jsonErr(err))
	}
	return nil
}

var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func parseResources(top map[string]json.RawMessage, c *Config) error {
	if raw, ok := top["capabilities"]; ok {
		if err := strictResource(raw, &c.Capabilities, "capabilities"); err != nil {
			return err
		}
		seen := map[string]bool{}
		for i, v := range c.Capabilities {
			if !slices.Contains([]string{"kv", "queues", "alarms", "storage", "cron"}, v) {
				return ferr(fmt.Sprintf("capabilities[%d]", i), "must be kv, queues, alarms, storage or cron")
			}
			if seen[v] {
				return ferr("capabilities", "duplicate capability")
			}
			seen[v] = true
		}
	}
	if raw, ok := top["queues"]; ok {
		var items []json.RawMessage
		if err := strictResource(raw, &items, "queues"); err != nil {
			return err
		}
		if len(items) > queues.MaxQueuesPerEnv {
			return ferr("queues", "too many queues")
		}
		seen := map[string]bool{}
		for i, it := range items {
			f := fmt.Sprintf("queues[%d]", i)
			q := Queue{Mode: queues.ModePull, MaxBatchSize: queues.DefaultBatchSize, MaxBatchTimeout: int(queues.DefaultBatchWait / time.Second), Concurrency: queues.DefaultConcurrency, MaxAttempts: queues.DefaultMaxAttempts, TimeoutSeconds: int(queues.DefaultTimeout / time.Second), RetentionSeconds: int(queues.DefaultRetention / time.Second)}
			if err := strictResource(it, &q, f); err != nil {
				return err
			}
			// Explicit nulls must not silently restore defaults.
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(it, &fields)
			for k, v := range fields {
				if isNull(v) {
					return ferr(f+"."+k, "must not be null")
				}
			}
			if !queues.ValidName(q.Name) || seen[q.Name] {
				return ferr(f+".name", "must be a unique queue name (1-63 lowercase letters, digits, hyphens or underscores)")
			}
			seen[q.Name] = true
			if _, ok := fields["mode"]; !ok && q.ConsumerServiceID != "" {
				q.Mode = queues.ModePush
			}
			switch q.Mode {
			case queues.ModePush:
				if q.ConsumerServiceID == "" {
					q.ConsumerServiceID = "self"
				}
				if q.ConsumerServiceID != "self" {
					return ferr(f+".consumer_service_id", "invalid service ID")
				}
				if len(q.Path) > 512 || validPath(q.Path) != nil {
					return ferr(f+".path", "must be a local HTTP path, at most 512 bytes")
				}
			case queues.ModePull:
				if q.ConsumerServiceID != "" || q.Path != "" {
					return ferr(f, "pull queues cannot have a consumer or path")
				}
			default:
				return ferr(f+".mode", "must be push or pull")
			}
			for _, v := range []struct {
				name      string
				n, lo, hi int
			}{
				{"max_batch_size", q.MaxBatchSize, 1, queues.MaxBatchSize}, {"max_batch_timeout", q.MaxBatchTimeout, 0, int(queues.MaxBatchWait / time.Second)},
				{"concurrency", q.Concurrency, 1, queues.MaxConcurrency}, {"max_attempts", q.MaxAttempts, 1, queues.MaxMaxAttempts},
				{"timeout_seconds", q.TimeoutSeconds, 1, int(queues.MaxTimeout / time.Second)}, {"retention_seconds", q.RetentionSeconds, int(queues.MinRetention / time.Second), int(queues.DefaultRetention / time.Second)},
			} {
				if v.n < v.lo || v.n > v.hi {
					return ferr(f+"."+v.name, "must be %d to %d", v.lo, v.hi)
				}
			}
			c.Queues = append(c.Queues, q)
		}
	}
	if raw, ok := top["buckets"]; ok {
		if err := strictResource(raw, &c.Buckets, "buckets"); err != nil {
			return err
		}
		if len(c.Buckets) > 1 {
			return ferr("buckets", "at most one bucket binding per service")
		}
		var items []map[string]json.RawMessage
		_ = json.Unmarshal(raw, &items)
		for i := range c.Buckets {
			for k, v := range items[i] {
				if isNull(v) {
					return ferr(fmt.Sprintf("buckets[%d].%s", i, k), "must not be null")
				}
			}
			b := &c.Buckets[i]
			if !bucketRE.MatchString(b.Name) || strings.Contains(b.Name, "..") || strings.Contains(b.Name, ".-") || strings.Contains(b.Name, "-.") || net.ParseIP(b.Name) != nil {
				return ferr("buckets.name", "must be an S3 bucket name (3-63 lowercase letters, digits, dots or hyphens)")
			}
			if b.Permission == "" {
				b.Permission = "write"
			}
			if b.Permission != "read" && b.Permission != "write" {
				return ferr("buckets.permission", "must be read or write")
			}
		}
	}
	return nil
}
