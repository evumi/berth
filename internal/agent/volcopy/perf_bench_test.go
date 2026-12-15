package volcopy

import (
	"fmt"
	"testing"
)

func BenchmarkVolcopyMatchExclude(b *testing.B) {
	globs := []string{
		"*.tmp",
		"*.log",
		"*.swp",
		"cache/**",
		"tmp/**",
		"var/cache/**",
		"node_modules/**",
		"data/sessions/*.sess",
		"logs/2026/*/*.gz",
		".git/**",
		"build/artifacts/**",
		"dist/**/*.map",
		"uploads/temp/*",
		"backups/*.bak",
		"metrics/raw/**",
		"thumbs/?/img_*.webp",
		"var/run/*.pid",
		"spool/mail/**",
		"debug/heap_*.pprof",
		"vendor/cache/**",
	}
	paths := make([]string, 1000)
	for i := range paths {
		switch i % 10 {
		case 0:
			paths[i] = fmt.Sprintf("var/cache/shards/shard-%02d/item-%04d.bin", i%16, i)
		case 1:
			paths[i] = fmt.Sprintf("app/uploads/user-%03d/doc-%04d.pdf", i%50, i)
		case 2:
			paths[i] = fmt.Sprintf("app/data/records/2026/12/rec-%04d.json", i)
		case 3:
			paths[i] = fmt.Sprintf("dist/assets/chunks/chunk-%04d.js.map", i)
		case 4:
			paths[i] = fmt.Sprintf("app/static/images/photo-%04d.jpg", i)
		case 5:
			paths[i] = fmt.Sprintf("app/logs/service-%02d/worker-%04d.log", i%8, i)
		default:
			paths[i] = fmt.Sprintf("app/storage/tenant-%02d/bucket/sub/file-%04d.dat", i%20, i)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		matched := 0
		for _, p := range paths {
			if MatchExclude(p, globs) {
				matched++
			}
		}
		if matched == 0 {
			b.Fatal("expected some matches")
		}
	}
}
