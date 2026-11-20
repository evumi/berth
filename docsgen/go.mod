module github.com/evumi/berth/docsgen

go 1.27.0

toolchain go1.27.4

require (
	github.com/evumi/berth/cli v0.0.0
	github.com/yuin/goldmark v1.8.7
)

replace github.com/evumi/berth/cli => ../cli
