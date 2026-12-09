# Contributing to ferry

## Dev setup

```sh
git clone https://github.com/Xara-AI/ferry.git
cd ferry
make build
make test
make lint
```

Requires Go 1.27+ and `git`. No CGO, no external services: the test suite
runs its own in-process SSH/SFTP server and creates throwaway git repos.

## Before opening a PR

- `gofmt`, `go vet`, and `golangci-lint run` must be clean.
- `go test -race ./...` must pass.
- New dependencies are a big deal in this repo (see `CLAUDE.md`'s minimal
  dependencies constraint): justify any addition to `go.mod` in the PR
  description.
- Never log, print or return a private key or a secret, tests included.
  Tests generate their own throwaway keys.
- No em dashes or en dashes anywhere (code, comments, docs, commit
  messages).
