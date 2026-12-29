TOFU ?= $(shell command -v tofu)

.PHONY: default build install fmt lint test test-kind docs

default: fmt lint install docs

build:
	go build -o terraform-provider-agent-substrate .

install:
	go install .

fmt:
	gofmt -w .
	$(TOFU) fmt -recursive examples

lint:
	golangci-lint run ./...

# Unit tests, and provider tests that run OpenTofu against an in-process fake of
# ate-api-server. No cluster needed.
test:
	TF_ACC_TERRAFORM_PATH=$(TOFU) TF_ACC_PROVIDER_NAMESPACE=dasslk TF_ACC_PROVIDER_HOST=registry.opentofu.org \
		go test -count=1 -timeout 15m ./...

# One test against a real Substrate. See .github/workflows/kind.yml for what it
# needs.
test-kind:
	TEST_KIND=1 TF_ACC=1 TF_ACC_TERRAFORM_PATH=$(TOFU) TF_ACC_PROVIDER_NAMESPACE=dasslk TF_ACC_PROVIDER_HOST=registry.opentofu.org \
		go test -count=1 -timeout 30m -v -run '^TestKind$$' ./internal/provider

# Regenerate docs/ from the schema and examples/.
docs:
	TOFU=$(TOFU) go generate ./...
