# Stack setup and teardown belong to disposable CI runners, never to make.
SHELL := /bin/sh
.SHELLFLAGS := -eu -c
.DEFAULT_GOAL := verify
.PHONY: doctor docs docs-check test lint ui-test integration rollback-test verify

doctor:
	@export GOTOOLCHAIN=local; failed=0; check() { label="$$1"; shift; if "$$@" >/dev/null 2>&1; then echo "OK: $$label"; else echo "Missing or unavailable: $$label"; failed=1; fi; }; \
	check 'Go toolchain for go.mod' go list -m; \
	check 'Go race detector (CGO)' test "$$(go env CGO_ENABLED)" = 1; \
	check 'Brotli' brotli --version; \
	check 'Python 3' python3 --version; \
	check 'executable temporary directory for hooks' python3 scripts/check_commits.py --self-test; \
	check 'FSERVER_TEST_CADDY_BIN' test -x "$${FSERVER_TEST_CADDY_BIN:-}"; \
	check 'Docker Compose v2+' docker compose version; \
	check 'Docker daemon for live tests' docker info; \
	check 'Node, Playwright 1.63.0 and Chromium' node -e 'if(require("playwright/package.json").version!=="1.63.0") process.exit(1); require("playwright").chromium.launch().then(b=>b.close())'; \
	check 'GitHub REST access' gh api 'repos/{owner}/{repo}'; \
	check 'Git hooks' test "$$(git config core.hooksPath)" = .githooks; \
	exit "$$failed"

docs:
	python3 scripts/mcp_docs.py --write

docs-check:
	python3 scripts/mcp_docs.py

test:
	@test -x "$${FSERVER_TEST_CADDY_BIN:-}" || { echo 'Set FSERVER_TEST_CADDY_BIN (docs/TESTING.md)'; exit 1; }
	go test -race .

lint:
	go vet .
	@files="$$(gofmt -l -- *.go)"; test -z "$$files" || { echo "$$files"; exit 1; }
	go mod verify
	python3 scripts/check_release.py --self-test
	python3 scripts/check_consistency.py
	python3 -B tests/geoip_fixture.py check
	python3 -B scripts/test_check_consistency.py
	python3 -B scripts/test_mcp_docs.py
	python3 -B scripts/test_pr_flow.py
	python3 -B scripts/test_prepare_release.py
	@dir="$$(mktemp -d)"; trap 'rm -rf "$$dir"' EXIT; PYTHONPYCACHEPREFIX="$$dir" python3 -m py_compile scripts/*.py tests/*.py
	@for file in scripts/exe-dev-up.sh .githooks/commit-msg .githooks/pre-push; do sh -n "$$file"; done

ui-test:
	@for test in tests/ui_*.test.mjs; do node "$$test" || exit 1; done

integration:
	@test "$${FSERVER_DISPOSABLE_HOST:-}" = 1 || { echo 'Requires FSERVER_DISPOSABLE_HOST=1 on a disposable test host'; exit 1; }
	python3 -B tests/container_sandbox.py
	python3 -B tests/http_acceptance.py
	FSERVER_TEST_LARGE=1 python3 -B tests/mcp_live.py
	python3 -B tests/domain_live.py
	python3 -B tests/access_logging.py
	python3 -B tests/geoip_live.py

# Needs the released binaries it rolls back to (tests/registry_rollback.py).
rollback-test:
	python3 -B tests/registry_rollback.py

# lint includes docs-check via check_consistency.py.
verify: lint test ui-test
