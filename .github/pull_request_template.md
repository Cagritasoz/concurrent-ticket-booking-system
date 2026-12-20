## What

<!-- One or two sentences: what this pull request adds or fixes. -->

## Why

<!-- The roadmap step or the problem it solves. -->

## Changes

<!-- Short "-" bullets, one per change worth noticing. -->

-

## Extended explanations

<!-- Optional: details that need more than a bullet, such as a tricky rule, a lock order, a
     race and how it is tested, or a trade-off that was made. Delete this section if not needed. -->

## Checks

- [ ] `gofmt -l .` lists nothing, and `go vet ./...` passes
- [ ] `golangci-lint run` reports 0 issues
- [ ] `sqlc diff` is clean (the generated code is up to date)
- [ ] `go test -count=1 -race ./cmd/... ./internal/... ./migrations/...` passes
- [ ] New tests were mutation-checked (each one fails when the code is broken on purpose)
- [ ] Every race the change opens has a test
- [ ] `docs/open` matches the code, and `02-roadmap.md` is updated
- [ ] No migration already on `main` was edited (changes are new migrations)
- [ ] No secrets or `.env` values are committed
- [ ] CI is green
