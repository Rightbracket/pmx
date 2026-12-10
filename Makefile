.PHONY: build test it lint check docs install-skills

build:
	go build -o pmx ./cmd/pmx

test:
	go test ./...

# Integration tests talk to the real Bridge. With a read-only profile they
# only read. With a profile that may flag, label, move and manage, they also
# change mail, inside Folders/pmx-test and Labels/pmx-test-* only.
it:
	PMX_IT=1 go test ./internal/... -run IT -count=1 -v -timeout 20m

lint:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...

check: lint test

# Regenerate the command reference the pmx skill ships with.
docs:
	PMX_UPDATE_DOCS=1 go test ./internal/commands -run TestDocsAreCurrent -count=1

# Install the Claude Code skills for this user (~/.claude/skills).
SKILLS_DIR ?= $(HOME)/.claude/skills
install-skills:
	mkdir -p "$(SKILLS_DIR)"
	rm -rf "$(SKILLS_DIR)/pmx" "$(SKILLS_DIR)/pmx-config" "$(SKILLS_DIR)/pmx-spam"
	cp -R skills/pmx skills/pmx-config skills/pmx-spam "$(SKILLS_DIR)/"
	rm -rf "$(SKILLS_DIR)/pmx/evals" "$(SKILLS_DIR)/pmx-config/evals" "$(SKILLS_DIR)/pmx-spam/evals"
	@echo "Installed pmx, pmx-config and pmx-spam into $(SKILLS_DIR)"
