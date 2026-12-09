package cache

import "strings"

// A call is worth offering only where it saves output the LLM would
// otherwise generate for the same result: status, build, test, lint and
// verification commands, and edits. Exploration (ls, cat, rg, grep, find),
// one-off scripts and state-changing commands are not offered: the LLM
// writes those cheaply, their output is the information, and offering them
// lets the cache amplify the LLM's own exploration.
func Offerable(tool, family string) bool {
	if tool != "bash" {
		return false
	}
	for _, p := range offerable {
		if family == p || strings.HasPrefix(family, p+" ") {
			return true
		}
	}
	return false
}

// offerable are the command families that save output. The list is
// deliberately small; a miss only costs an offer, not correctness, and the
// library still ranks every call it knows.
var offerable = []string{
	// status: cheap, read-only, and the same call every time
	"git status", "git diff", "git log", "git show", "git branch", "git rev-parse",
	"git stash list", "git remote", "git describe",
	"docker ps", "docker images", "kubectl get", "kubectl describe",
	"systemctl status", "journalctl",

	// build and test
	"go test", "go build", "go vet",
	"pytest", "python -m pytest", "python3 -m pytest",
	"python -m unittest", "python3 -m unittest",
	"python -m py_compile", "python3 -m py_compile",
	"python -m compileall", "python3 -m compileall",
	"make", "ctest", "tox", "nox",
	"npm test", "npm run test", "npm run build", "npm run lint",
	"yarn test", "yarn build", "yarn lint", "pnpm test", "pnpm build", "pnpm lint",
	"cargo test", "cargo build", "cargo check", "cargo clippy",
	"mvn test", "mvn package", "mvn verify", "gradle test", "gradle build",
	"dotnet build", "dotnet test",
	"terraform validate", "terraform plan",
	"secstate validate", "secstate sync",

	// lint and type checks
	"ruff", "flake8", "pylint", "mypy", "pyright", "eslint", "tsc", "prettier",
	"golangci-lint", "staticcheck", "shellcheck", "hadolint", "yamllint", "jsonlint",
}
