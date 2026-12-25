# verity-disk-builder

verity-disk-builder builds OS images with Go's standard library. Its `registry` package downloads a signed container image and unpacks its arm64 file system into a directory.

## Quickstart

You need Go 1.27 or newer.

1. Run the checks:
   ```
   go run ./check
   ```

## Documentation

- [Image verification](docs/image-verification.md) covers what a download checks and what it accepts.
