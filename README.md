# verity-disk-builder

verity-disk-builder builds OS images with Go's standard library. Its first program downloads a signed container image and unpacks its arm64 file system into a directory.

## Quickstart

You need Go 1.27 or newer.

1. Unpack Red Hat's UBI Go image into a new directory, `rootfs`:
   ```
   go run ./pull-image signing-keys/redhat-release3.pem registry.access.redhat.com/ubi10/go-toolset:latest rootfs
   ```
   Run as root, the files take the owners and file capabilities that the image states. Run as another user, they are that user's.
2. Run the checks:
   ```
   go run ./check
   ```

## Documentation

- [Image verification](docs/image-verification.md) covers what a download checks and what it accepts.
