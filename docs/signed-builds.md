# Signed builds

`signed-go-build publish` uploads a file that a CI job made, under a statement that the repository's KMS key signs. `signed-go-build fetch` downloads it only while it is up to date.

```
signed-go-build publish -region R -bucket B -key alias/KEY -name NAME -commit C -version go=V FILE
signed-go-build fetch -region R -bucket B -key alias/KEY -name NAME -repository REPO -version go=V FILE
```

The statement holds the build's name, the commit, the tool versions, the build time, and the file's SHA-256. Each program records its own commit as the `signed-go-build` version, so compile it with `go build` from a clean checkout. The key is an `ECC_NIST_P256` signing key.

`fetch` downloads the build when its signature verifies, the file matches the signed SHA-256, the commit is the head of `main` in the CodeCommit repository, and each version matches. Both commands need the Go version, so a new Go release makes every build out of date. `-not-before` also rejects an older build. A `fetch` that exits with status 3 asks its caller to run the build's pipeline.

The bucket holds each file at `NAME/SHA256`, which a publish only creates, and the newest statement at `NAME/latest`, which a publish writes last. The programs take the credentials in `AWS_ACCESS_KEY_ID` and its companions, and otherwise the instance role's.
