module github.com/triskill/tret/engine

go 1.26.7

require github.com/pbinitiative/zenbpm v1.9.0

replace (
	github.com/armon/go-metrics => github.com/hashicorp/go-metrics v0.5.1
	github.com/mattn/go-sqlite3 => github.com/rqlite/go-sqlite3 v1.51.0
)
