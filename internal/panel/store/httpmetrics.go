package store

import "time"

// HTTPMetric is one ingress router's observed interval, aggregated into minute buckets.
// Counts have already been differenced; seconds excludes failed scrapes and long gaps.
type HTTPMetric struct {
	ServiceID     string
	EnvironmentID string
	NodeID        string
	Router        string
	At            time.Time
	LastSample    time.Time
	Seconds       float64
	QPS           float64 // read results sum each ingress router rate
	Statuses      map[int]int64
}
