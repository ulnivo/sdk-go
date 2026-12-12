# Contributing

Small fixes and clear bug reports are welcome. Ulnivo is a free service with no promises, so larger changes are best discussed in an issue first.

- Go 1.24 or newer, standard library plus `golang.org/x/text`: please do not add other dependencies.
- Run `gofmt`, `go vet ./...` and `go test ./...` before opening a pull request. Tests use the in-memory fake server and never contact a real one.
- `spec/` is a copy made from the backend by `scripts/sync-spec.ps1`; change it there, not here.
- The wire format (`spec/WIRE-FORMAT.md`) is fixed by the shared test vectors in `spec/vectors.json`. A change that breaks them is a format change, not a fix.
