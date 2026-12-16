KIA_COMMIT := $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)

.PHONY: kia clean

kia:
	mkdir -p bin
	CGO_ENABLED=0 go build -ldflags "-X github.com/Radon10043/kia/pkg/cli.Commit=$(KIA_COMMIT)" -o bin/kia ./cmd/kia

clean:
	rm -f bin/kia
