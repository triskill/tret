ENGINE ?= http://localhost:8080
CONFIG ?= config.example.yaml
BPMN ?=

.PHONY: engine engine-run engine-stop up down build install test run run-server deploy

## Build the ZenBPM engine binary at the pinned version (engine/ module)
engine:
	cd engine && go build -o ../bin/zenbpm github.com/pbinitiative/zenbpm/cmd/zenbpm

## Run the engine natively in the foreground (REST :8080, gRPC :9090, data in .engine-data/)
engine-run: engine
	@mkdir -p .engine-data && cd .engine-data && ../bin/zenbpm

## Stop the background engine started by `make run`
engine-stop:
	@test -f .engine-data/engine.pid && kill $$(cat .engine-data/engine.pid) && rm -f .engine-data/engine.pid || true

# Optional: run the engine (and UI) as containers instead of natively.
up:
	docker compose up -d

down:
	docker compose down

build:
	go build ./...

install:
	go install ./cmd/tret

test:
	go test ./...

run: engine
	@mkdir -p .engine-data
	@nohup ./bin/zenbpm > .engine-data/engine.log 2>&1 & echo $$! > .engine-data/engine.pid
	@echo "Engine running (PID $$(cat .engine-data/engine.pid)); stop with: make engine-stop"
	@$(MAKE) run-server CONFIG=$(CONFIG)

run-server:
	go run ./cmd/tret server $(if $(CONFIG),-config $(CONFIG),)

deploy:
	@test -n "$(BPMN)" || { echo "set BPMN=path/to/process.bpmn"; exit 2; }
	go run ./cmd/tret deploy -file "$(BPMN)" -engine "$(ENGINE)"
