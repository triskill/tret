# engine/ — building the ZenBPM engine binary

This is a separate Go module (not part of the root module) whose only job is
to build the [ZenBPM](https://github.com/pbinitiative/zenbpm) engine binary
at the exact version the root module depends on (v1.9.0).

Why a nested module: `go install github.com/pbinitiative/zenbpm/cmd/zenbpm@v1.9.0`
fails because the engine's `go.mod` contains `replace` directives, and Go refuses
to install packages from a dependency module with replaces. The engine's full
dependency tree is also deliberately absent from the root module's `go.sum` —
tret only imports the engine's protobuf client (`pkg/zenclient`).

Build:

```sh
make engine            # -> bin/zenbpm
# or from this directory:
go build -o ../bin/zenbpm github.com/pbinitiative/zenbpm/cmd/zenbpm
```

Run (single node, embedded storage, no Docker):

```sh
make engine-run        # REST :8080, gRPC :9090, data in .engine-data/
```

If you bump the engine version in the root `go.mod`, repeat `go get
github.com/pbinitiative/zenbpm/cmd/zenbpm@vX.Y.Z` here and copy the same
`replace` directives.
