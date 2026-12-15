.PHONY: build install-skill

build:
	go build -o chaincheck-mcp .

install-skill:
	mkdir -p $(HOME)/.config/opencode/skills
	rm -rf $(HOME)/.config/opencode/skills/chaincheck
	cp -R skills/chaincheck $(HOME)/.config/opencode/skills/chaincheck
	@echo "Installed chaincheck skill to $(HOME)/.config/opencode/skills/chaincheck"
