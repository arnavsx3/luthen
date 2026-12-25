.PHONY: up down ps logs health migrate seed test integration correctness demo fmt vet

COMPOSE ?= docker compose

up:
	$(COMPOSE) up -d --build

down:
	$(COMPOSE) down

ps:
	$(COMPOSE) ps

logs:
	$(COMPOSE) logs -f

health:
	./scripts/check-health.sh

migrate:
	$(COMPOSE) run --rm migrate

seed:
	./scripts/seed.sh

test:
	go test ./...

integration:
	@echo "integration: not implemented until M1" >&2
	@exit 1

correctness:
	@echo "correctness: not implemented until M7" >&2
	@exit 1

demo:
	@echo "demo: not implemented until M7" >&2
	@exit 1

fmt:
	gofmt -w .

vet:
	go vet ./...
