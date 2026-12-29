.PHONY: help install dev-install format lint type-check test test-cov clean build publish check ci generate-api clean-api

# Default target
help: ## Show this help message
	@echo "Available commands:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}'

install: ## Install package dependencies
	uv sync

dev-install: ## Install package with development dependencies and regenerate API clients
	uv sync --all-extras
	$(MAKE) generate-api

format: ## Format code with ruff
	uv run ruff format .

lint: ## Run linting with ruff
	uv run ruff check .

type-check: ## Run type checking with pyright
	uv run pyright

test: ## Run tests
	uv run pytest

test-cov: ## Run tests with coverage
	uv run pytest --cov=src/opensandbox --cov-report=html --cov-report=term

clean: ## Clean build artifacts
	rm -rf build/
	rm -rf dist/
	rm -rf *.egg-info/
	rm -rf .pytest_cache/
	rm -rf .coverage
	rm -rf htmlcov/
	find . -type d -name __pycache__ -exec rm -rf {} +
	find . -name "*.pyc" -delete

build: generate-api ## Build package with API generation
	uv build

publish: ## Publish to PyPI (requires authentication)
	uv publish

# Development workflow targets
check: lint type-check ## Run all code quality checks

ci: dev-install check test ## Run CI pipeline locally

generate-api: ## Generate API clients from OpenAPI specs (using openapi-python-client)
	uv run python scripts/generate_api.py

clean-api: ## Clean generated API client code
	rm -rf src/opensandbox/api/execd/
	rm -rf src/opensandbox/api/egress/
	rm -rf src/opensandbox/api/lifecycle/
	rm -rf src/opensandbox/api/diagnostic/
