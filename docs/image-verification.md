# Image verification

`registry.Pull` takes an RSA public key, an image as `registry/repository:tag`, and the path of a new directory, which it creates. It unpacks the image only after these checks:

- A cosign signature under the key names the digest of the tag's index and the identity `registry/repository:tag`.
- A second such signature names the digest of the index's linux/arm64 manifest.
- Each layer has the size and SHA-256 digest that the signed manifest states.
- The image configuration has the SHA-256 digest that the signed manifest states.

The package reads gzip layers and RSA keys. Another layer type or key type stops it. It skips device and FIFO entries, and of the extended attributes it sets `security.capability` alone. Every path stays inside the directory, and a failure removes the directory.

`signing-keys/redhat-release3.pem` is Red Hat's release key 3, which signs the UBI images.
