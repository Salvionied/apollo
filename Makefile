# Determine root directory
ROOT_DIR=$(shell dirname $(realpath $(firstword $(MAKEFILE_LIST))))

# Gather all .go files for use in dependencies below
GO_FILES=$(shell find $(ROOT_DIR) -name '*.go')

.PHONY: mod-tidy clean format golines test changelog

mod-tidy:
	# Needed to fetch new dependencies and add them to go.mod
	go mod tidy

clean:
	rm -f tmp/*

format:
	go fmt ./...
	gofmt -s -w $(GO_FILES)

golines:
	golines -w --ignore-generated --chain-split-dots --max-len=80 --reformat-tags .

test:
	go test -v -race ./...

# CHANGELOG.md is generated: git-cliff writes the sections for the commits after
# CHANGELOG_FROM, and changelog/history.md holds everything older.
# Usage: make changelog VERSION=v2.4.0   (omit VERSION for an Unreleased section)
GIT_CLIFF ?= git-cliff
CHANGELOG_FROM ?= 5126b8d4e5d6463f934aad7de8f94051d822c478

changelog:
	@command -v $(GIT_CLIFF) >/dev/null || { echo "git-cliff is required: https://git-cliff.org/docs/installation" >&2; exit 1; }
	@case "$(VERSION)" in ''|v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "VERSION must look like v2.4.0" >&2; exit 1;; esac
	@$(GIT_CLIFF) --config cliff.toml $(if $(VERSION),--tag $(VERSION)) --output CHANGELOG.md.tmp $(CHANGELOG_FROM)..HEAD \
		&& { echo; cat changelog/history.md; } >> CHANGELOG.md.tmp \
		&& mv CHANGELOG.md.tmp CHANGELOG.md \
		|| { rm -f CHANGELOG.md.tmp; exit 1; }
