# verity-disk-builder

verity-disk-builder builds OS images with Go's standard library. It builds the stages of [sealed-Go-Linux](https://github.com/varuniyer/sealed-Go-Linux)'s image, and runs each stage's commands under [confined](https://github.com/varuniyer/confined).

## Quickstart

You need an arm64 Linux machine, root, Go 1.27 or newer, and checkouts of sealed-Go-Linux and confined.

1. Build confined's init and this repository's program:
   ```
   (cd ../confined/init && go build -o /usr/local/bin/confined-init .)
   go build -o /usr/local/bin/build-stage ./build-stage
   ```
2. Build a stage, such as `ca-certificates`, into a new work directory:
   ```
   touch ../sealed-Go-Linux/go-version
   systemd-run --wait --pipe -p Delegate=yes -p WorkingDirectory=$PWD build-stage -context ../sealed-Go-Linux -work /var/lib/build ca-certificates
   ```
3. Run the checks:
   ```
   go run ./check
   ```

## Documentation

- [Stages](docs/stages.md) covers the stages, their arguments, the work directory, and what the context directory holds.
- [Signed packages](docs/signed-packages.md) covers how a CI build publishes a file and how a later build fetches it.
- [Image verification](docs/image-verification.md) covers what a base image's download checks and what it accepts.
