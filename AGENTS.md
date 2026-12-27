# Repository Guidelines

## Project Structure & Module Organization
- Backend entrypoint: `cmd/netronome`.
- Feature packages: `internal/` (agent, monitor, speedtest, scheduler, notifications, tailscale, etc.).
- Reusable helpers: `pkg/`.
- Web UI: `web/src` (Vite + React), build output in `web/dist`.
- Docker Compose files match `distrib/docker/docker-compose*.yml`.
- Agent guides live in `docs/agents/` and architecture decision records in `docs/adr/`. Keep local notes in `ai_docs/`, which Git ignores.
- User docs site: `documentation/` (Astro Starlight, deployed to netrono.me by Netlify).

## Documentation Prose (Hard Rule)
Write every page in `documentation/`, `docs/`, and `README.md` in Simplified Technical English (ASD-STE100, plain mode). This covers new text and every text you change. The rules:
- Procedures: imperative mood, one instruction per sentence, 20 words at most. Descriptions: simple tenses, 25 words at most, one topic per paragraph.
- Put the condition first, with a comma: "If the build fails, read the log."
- Use active voice with a named actor, and simple tenses ("completed", not "has completed").
- Use only the modals `can`, `will`, and `must`. A required "should" becomes "must". Delete an optional one.
- Write complete sentences: articles, "that", and verbs stay. Spell out contractions, arrows, and abbreviations.
- Punctuate with periods and commas. Use a colon only before a list, an example, or a code block. Use no semicolons and no dashes between clauses.
- Give each word one meaning per document: "make sure that" for check, verify, confirm, and ensure, and "configuration" for config, settings, and options. Keep one term per concept.
- Define a concept term at its first use, in under ten words. Name the host, the folder, the flag, or the prior step that a command needs.
- State the fact, the mechanism, or the number. Replace tone words with plain ones ("use" for leverage or utilize, "help" for facilitate, "is" for serves as). Cut simply, seamlessly, robust, powerful, crucial, delve, enhance, "in order to", "it is worth noting", "not just X, but Y", an "-ing" clause after a comma, forced groups of three, and closing summaries.
- Format: sentence-case headings, straight quotes, no emoji, no bold for emphasis. Use a vertical list for three or more parallel items.
- Warnings: the command or condition first, then the risk.
- Use American spelling. Keep code, commands, identifiers, error text, and product names exactly as they are.

## Build, Test, and Development Commands
- `make build`: installs web deps, builds the UI, embeds assets, compiles `bin/netronome`.
- `make run`: builds and runs `serve --config config/config.toml`.
- `make dev`: starts Vite + Go watcher (`air`) in tmux.
- `make watch`: runs Go watcher only (prompts to install `air` if missing).
- `make docker-build` / `make docker-run`: build and run a Docker image.
- `pnpm -C web dev|build|lint`: frontend dev server, production build, lint. After `pnpm -C web build`, run `touch web/dist/.gitkeep` to restore the tracked file that Vite deletes. `make build` restores it automatically.
- `pnpm -C web test`: frontend unit tests (`node:test`, no test framework). CI runs this in the web job.
- `pnpm -C web exec tsc -p tsconfig.app.json --noEmit`: frontend type check, including tests. CI runs this in the web job. Without `-p`, `tsc` checks no files because `web/tsconfig.json` contains only project references.
- `go test ./...`: backend unit tests.
- If the server stops with `applied migration number on db cannot be greater than the defined migration list` after a branch switch, the local database has migrations that the branch does not have. Back up `config/netronome.db` and its `-wal` and `-shm` files. Then run `sqlite3 config/netronome.db "DELETE FROM schema_migrations WHERE id >= N;"`, where N is the number of migration files on the branch. The columns that those migrations added stay. If you switch back, the `ALTER TABLE ... ADD COLUMN` of those migrations fails with `duplicate column name`.

## Coding Style & Naming Conventions
- Go: `gofmt` or `goimports`, Go 1.27 target. If `go.mod` needs a newer Go, change these in the same PR:
  - `GO_VERSION` in `.github/workflows/release.yml`.
  - The `golang:` image in `distrib/docker/ci.Dockerfile`. The release workflow builds the Docker image from this file.
  - The `golang:` image in `distrib/docker/Dockerfile`.
  - The Go prerequisite in `documentation/src/content/docs/help/build-from-source.md`.
  - The Go target on this line.
- Migrations: give each new file in `internal/database/migrations/sqlite/` and `postgres/` a three-digit number higher than every existing number, such as `027_` after `026_`. The migrator counts the applied rows and runs only the files after that count, in filename order. A new file that sorts before an applied file moves that applied file after the count. The upgrade then runs the applied file again and skips the new file. If the applied file cannot run twice, the upgrade fails, for example with `duplicate column name`. Otherwise the upgrade gives no error. A fresh install runs every file, so the tests pass. After a rebase onto `develop`, make sure that each new migration still has a number higher than every migration on `develop`. If your local database ran a migration of the branch before the rebase, restore a backup from before that migration or delete the local database.
- TypeScript: 2-space indentation, PascalCase components, camelCase utilities.
- Tailwind tokens should align with the `@theme` block in `web/src/index.css`.
- `make lint` checks restricted Go imports and lints Go changes since the merge base with `develop`. CI runs only `make lint-imports` for linting. `pnpm -C web lint` fails on `develop` with existing ESLint errors and does not run in CI.
- Before you write logic that a published spec or format defines (Markdown, HTML, URLs, CSV, semver, cron, time zones), use a well-proven library for it. Name the library in the PR body. If hand-written logic of this kind needs a second fix for an edge case, replace it with the library.

### Comments

Default to no comment. Add one line only for a constraint the code cannot show: a hidden constraint, a workaround (link the issue or upstream bug), or a link to another file.

Add an interface comment on the exported entry point of a module when the signature cannot show what a caller must know: behavior, side effects, errors, preconditions, or units. Describe what the caller sees, not how the code works. If the comment needs more than a few lines, the module is shallow: fix the design first.

- Delete a comment that restates the code, such as step narration, section banners, or the function name above the function.
- Put the history of an edit in the commit message.
- Leave out commented-out code and unprompted `TODO` or `FIXME` markers.
- Older comments are no reason to add more.
- When you change a line that has a comment, update or delete the comment.

## Testing Guidelines
- Go tests live alongside code as `*_test.go`.
- Frontend tests live alongside code as `*.test.ts` and use `node:test`; do not add a test framework.
- Prefer table-driven tests for new backend logic.
- `go run ./scripts/speedtest-rig` starts a local proxy that simulates Speedtest.net for offline runs. It provides the server list, user information and two test servers (IDs `1001` and `1002`). Start `netronome serve` with `HTTP_PROXY` and `HTTPS_PROXY` set to the proxy address (default `http://127.0.0.1:18080`), `NO_PROXY=127.0.0.1` and `SSL_CERT_FILE` set to the certificate the proxy writes (`-ca`, default `ca.pem` in the current directory). Set `NETRONOME__DB_TYPE=sqlite` and `NETRONOME__DB_PATH` to a new file, so that the simulated servers and results stay out of your normal database. The rig writes a new certificate on each start, so restart `netronome serve` after you restart the rig. Use `-broken 1002` to make uploads to server `1002` fail. Use `-h` to list the flags.
- `database.New` returns one shared instance per process until `Close`. If a test opens a database, do not call `t.Parallel()`. Close the database in `t.Cleanup`.
- If you skip tests, note why in the PR description.

## Commit & Pull Request Guidelines
- Conventional Commits: `feat|fix|refactor|build|ci|chore|docs|style|perf|test`.
- Keep changes scoped; avoid unrelated refactors and mass formatting.
- Write the PR body with `.github/pull_request_template.md` and follow its comments.
- For issue-driven fixes, review attached screenshots/log images before coding.
- Use `pnpm` only; do not add `package-lock.json`.

## Security & Configuration Tips
- Keep secrets out of Git; use `.env` and redact `config/config.toml`.
- Avoid committing real GeoLite databases or generated logs.
- SQLite `.db` files are gitignored; do not commit them.
- If a configuration change affects behavior, update the user documentation in `documentation/src/content/docs/`.

## Agent skills

### Issue tracker

Issues live in GitHub Issues on `autobrr/netronome`, via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

The five canonical triage roles, each label string equal to its name. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.
