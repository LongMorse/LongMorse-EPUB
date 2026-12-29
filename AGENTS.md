# Agent Instructions

## Required Pre-Commit Checks

Before proposing or making any commit, always run the full repository check suite from the repository root:

```sh
make hygiene && make lint && make test && make build
```

- `make lint` runs `gofmt -l .`, `go vet ./...`, and `golangci-lint run ./...` (using `.golangci.yml`, which enforces `gocognit` with `min-complexity: 15` and `nestif` on **both** production and `*_test.go` files). Do **not** substitute `go vet` or `go test` alone for `make lint`.
- Fix lint and complexity issues by refactoring into focused helpers rather than adding `//nolint` suppressions. Any unavoidable `//nolint` must specify the linter and an explanation, and must be reviewed with and approved by the human user.
- See [LongMorse CONTRIBUTING.md](https://github.com/LongMorse/LongMorse/blob/main/CONTRIBUTING.md) (which governs core and all plugins) for full contributor guidelines, LLM policy, and public-repo hygiene rules.

## Workflow & Git Conventions

- Leave edits uncommitted until explicitly asked to commit.
- Run `git add --intent-to-add <path>` for any newly created file so it appears in `git diff`.
- Do not push to remotes or run container/deployment commands (e.g., `podman`) unless explicitly requested.
- When referencing an issue in a commit message, put `Fixes #<N>` on a separate line in the commit body (not inline in the subject line).
- Do not add LLM `Co-Authored-By` tags to commit messages.

## Testing & Verification

- Cover new runtime paths with meaningful tests for common and error paths. Do not write timing-sensitive tests; when testing against race conditions, use mocked timers.
- When reporting test coverage for new or changed code, describe both semantic coverage (which behaviors/paths are exercised) and numeric coverage.

## Public-Repo Hygiene

- Never mention private plugins, private upstream URLs, internal codenames, or local filesystem paths in tracked files, documentation, or comments.
- No copyright statements in code files (see [LongMorse CONTRIBUTING.md](https://github.com/LongMorse/LongMorse/blob/main/CONTRIBUTING.md)).

## Communication

- Describe effort using concrete complexity and scope (files touched, components affected, edge cases, risks, dependencies) rather than time estimates.
