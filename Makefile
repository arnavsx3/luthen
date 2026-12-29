.PHONY: up down ps logs health migrate seed secrets keys test integration correctness demo fmt vet

COMPOSE ?= docker compose
LUTHEN_UID ?= $(shell id -u)
LUTHEN_GID ?= $(shell id -g)
export LUTHEN_UID LUTHEN_GID

up: keys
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

secrets:
	./scripts/generate-secrets.sh

keys:
	./scripts/generate-keys.sh

test:
	go test ./...

IDENTITY_TEST_DATABASE_URL ?= postgres://identity_app:luthen_identity_dev@127.0.0.1:5432/identity?sslmode=disable
PROFILE_TEST_DATABASE_URL ?= postgres://profile_app:luthen_profile_dev@127.0.0.1:5432/profile?sslmode=disable
ORDERS_TEST_DATABASE_URL ?= postgres://orders_app:luthen_orders_dev@127.0.0.1:5432/orders?sslmode=disable
SEARCH_SOURCE_TEST_DATABASE_URL ?= postgres://search_source_app:luthen_search_source_dev@127.0.0.1:5432/search_source?sslmode=disable
SEARCH_INDEX_TEST_DATABASE_URL ?= postgres://search_index_app:luthen_search_index_dev@127.0.0.1:5432/search_index?sslmode=disable
ORCHESTRATOR_TEST_DATABASE_URL ?= postgres://orchestrator_app:luthen_orchestrator_dev@127.0.0.1:5432/orchestrator?sslmode=disable
KEYS_TEST_DATABASE_URL ?= postgres://keys_app:luthen_keys_dev@127.0.0.1:5432/keys?sslmode=disable

integration:
	@docker compose ps --status running --services | grep -qx postgres || { echo "integration: postgres is not running; run 'make up' first" >&2; exit 1; }
	IDENTITY_TEST_DATABASE_URL='$(IDENTITY_TEST_DATABASE_URL)' \
	PROFILE_TEST_DATABASE_URL='$(PROFILE_TEST_DATABASE_URL)' \
	ORDERS_TEST_DATABASE_URL='$(ORDERS_TEST_DATABASE_URL)' \
	SEARCH_SOURCE_TEST_DATABASE_URL='$(SEARCH_SOURCE_TEST_DATABASE_URL)' \
	SEARCH_INDEX_TEST_DATABASE_URL='$(SEARCH_INDEX_TEST_DATABASE_URL)' \
	ORCHESTRATOR_TEST_DATABASE_URL='$(ORCHESTRATOR_TEST_DATABASE_URL)' \
	KEYS_TEST_DATABASE_URL='$(KEYS_TEST_DATABASE_URL)' \
	go test -p 1 -tags=integration ./...

CORRECTNESS_SCENARIOS ?=
CORRECTNESS_SEED ?=

correctness:
	@docker compose ps --status running --services | grep -qx postgres || { echo "correctness: postgres is not running; run 'make up' first" >&2; exit 1; }
	IDENTITY_TEST_DATABASE_URL='$(IDENTITY_TEST_DATABASE_URL)' \
	PROFILE_TEST_DATABASE_URL='$(PROFILE_TEST_DATABASE_URL)' \
	ORDERS_TEST_DATABASE_URL='$(ORDERS_TEST_DATABASE_URL)' \
	SEARCH_SOURCE_TEST_DATABASE_URL='$(SEARCH_SOURCE_TEST_DATABASE_URL)' \
	SEARCH_INDEX_TEST_DATABASE_URL='$(SEARCH_INDEX_TEST_DATABASE_URL)' \
	ORCHESTRATOR_TEST_DATABASE_URL='$(ORCHESTRATOR_TEST_DATABASE_URL)' \
	KEYS_TEST_DATABASE_URL='$(KEYS_TEST_DATABASE_URL)' \
	CORRECTNESS_SCENARIOS='$(CORRECTNESS_SCENARIOS)' \
	CORRECTNESS_SEED='$(CORRECTNESS_SEED)' \
	go test -count=1 -p 1 -tags=correctness ./internal/testutil -run '^TestCorrectnessHarness$$' -timeout 30m -v

demo:
	@echo "demo: not implemented until M7" >&2
	@exit 1

fmt:
	gofmt -w .

vet:
	go vet ./...
