.PHONY: dev demo test crash bench lint

dev:     ## run everything locally; needs only Go
	go run ./cmd/dev
demo:    ## walk through the product against a running `make dev`
	./scripts/demo.sh
test:    ## unit and integration tests, with the race detector
	go test -race ./...
crash:   ## kill -9 a worker under load and check nothing is lost
	./scripts/crash_test.sh
bench:
	go test -run '^$$' -bench . -benchmem ./internal/detect
lint:
	test -z "$$(gofmt -l .)" && go vet ./...
