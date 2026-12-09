# ferry

A single-binary deploy server. ferry pulls a git repo, optionally builds it,
ships only the files that changed to one or more servers over SSH/SFTP, runs
commands there, and exposes all of it (setup, operation, history, live logs)
over a JSON HTTP API.

One binary, one data directory, `git` as the only host dependency.

## Why

TODO

## Quickstart

TODO

## Running it

### Container / LXC (the way we run it)

TODO

### Bare host / systemd

TODO

### Docker

TODO

## CLI reference

TODO

## HTTP API reference (`ferry serve`)

TODO

## How a deploy works

TODO

## Honest limitations

TODO

## License

MIT. See [LICENSE](LICENSE).

Built and maintained by [Xara](https://xara.bot): we deploy with ferry in production.
