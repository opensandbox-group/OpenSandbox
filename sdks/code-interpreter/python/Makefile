.PHONY: help install dev-install format lint type-check test test-cov clean build publish check ci

# Default target
help: ## Show this help message
	@echo "Available commands:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}'

install: ## Install package dependencies
	uv sync

dev-install: ## Install package with development dependencies
	uv sync --group dev

format: ## Format code with ruff
	uv run ruff format .

lint: ## Run linting with ruff
	uv run ruff check .

type-check: ## Run type checking with pyright
	uv run pyright

test: ## Run tests
	uv run pytest

test-cov: ## Run tests with coverage
	uv run pytest --cov=src/code_interpreter --cov-report=html --cov-report=term

clean: ## Clean build artifacts
	rm -rf build/
	rm -rf dist/
	rm -rf *.egg-info/
	rm -rf .pytest_cache/
	rm -rf .coverage
	rm -rf htmlcov/
	find . -type d -name __pycache__ -exec rm -rf {} +
	find . -name "*.pyc" -delete

build: ## Build package
	uv build

publish: ## Publish to PyPI (requires authentication)
	uv publish

# Development workflow targets
check: lint type-check ## Run all code quality checks

ci: dev-install check test ## Run CI pipeline locally
