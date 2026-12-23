# Contributing

```sh
go test ./...          # needs git and ssh-keygen; no network, Docker or root
go vet ./... && gofmt -l .
```

- `internal/cli/e2e_test.go` runs the real program against a real git repository with signed tags. A change in behaviour
  needs a test there.
- Anything that can fail is one of two kinds. If the **release** is at fault, it is rejected for good. If the **server or
  the network** is at fault, nothing is rejected and the next run tries again (`ErrWaiting`). Do not mix them up:
  a good release that is rejected by mistake needs a person to fix it.
- State is saved **before** a step starts, so that the next run knows what a crash interrupted.
- The tool's name is in `internal/brand` and in the folder `cmd/deployer`. The example config, workflows and documents
  repeat it.

To publish a version, push a tag such as `v0.1.0`.
