// Command docsgen writes the data the web app's /docs pages read: the command table, the
// rendered guides, one Markdown twin per page, and llms.txt. Run it before `pnpm build`
// (`make docs-data`); the output is generated and ignored by git.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"

	"github.com/evumi/berth/docsgen/internal/gen"
)

func main() {
	out := flag.String("out", "../web/public", "the web app's public directory")
	version := flag.String("version", "", "release tag to embed in docs (default: BERTH_RELEASE_VERSION, VERSION, or latest git tag)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	if err := gen.Build(context.Background(), gen.Options{Out: *out, Version: *version}); err != nil {
		log.Error("docsgen failed", "err", err)
		os.Exit(1)
	}
}
