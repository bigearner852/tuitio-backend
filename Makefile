FUZZTIME ?= 30s

.PHONY: lint test fuzz

# Requires golangci-lint v2: https://golangci-lint.run/docs/welcome/install/
lint:
	golangci-lint run

test:
	go test ./...

fuzz:
	go test ./internal/store -run='^$$' -fuzz=FuzzDecodeCursors -fuzztime=$(FUZZTIME)
