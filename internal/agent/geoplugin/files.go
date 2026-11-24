package geoplugin

import (
	"context"
	"log/slog"
	"time"

	maxminddb "github.com/oschwald/maxminddb-golang/v2"
)

// OpenFiles is a Manager that serves the given database files as they are: no download, no
// refresh, no checksum or recency check. An empty path leaves that database out (for city, the
// setting is then off). It exists for benchmarks and tools that look up addresses in files
// they already have; the agent itself goes through Configure.
func OpenFiles(countryPath, cityPath string) (*Manager, error) {
	m := &Manager{ctx: context.Background(), log: slog.Default(), country: slot{ds: countryData}, city: slot{ds: cityData}, stop: make(chan struct{}), loopDone: make(chan struct{})}
	close(m.loopDone) // no refresh loop runs
	for _, f := range []struct {
		s    *slot
		path string
	}{{&m.country, countryPath}, {&m.city, cityPath}} {
		if f.path == "" {
			continue
		}
		r, err := maxminddb.Open(f.path)
		if err != nil {
			m.Close()
			return nil, err
		}
		f.s.want, f.s.reader, f.s.month, f.s.loadedAt = true, r, "file", time.Now()
	}
	m.cityOn.Store(m.city.want)
	return m, nil
}
