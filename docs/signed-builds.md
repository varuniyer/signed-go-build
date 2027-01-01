# Signed builds

`signed-go-build publish` uploads a file that a CI job made, under a statement that the repository's KMS key signs. `signed-go-build fetch` downloads it only while it is up to date.

The statement holds the build's name, the commit, the versions of the tools and of each library module, the build time, and the file's SHA-256. Each program records its own commit as the `signed-go-build` version, so compile it with `go build` from a clean checkout. The key is an `ECC_NIST_P256` signing key.

`fetch` downloads the build when its signature verifies, the file matches the signed SHA-256, each version matches, and, when `-repository` names a CodeCommit repository, the commit is the head of its `main`. A build that is published only when its inputs change is fetched without `-repository`. Both commands need the Go version, so a new Go release makes every build out of date. `-not-before` also rejects an older build. A `fetch` that exits with status 3 asks its caller to run the build's pipeline.

The bucket holds each file at `NAME/SHA256`, which a publish only creates, and the newest statement at `NAME/latest`, which a publish writes last. The programs take the credentials in `AWS_ACCESS_KEY_ID` and its companions, and otherwise the instance role's.

Other repositories import five packages. The `signedbuild` package holds the statement, its signature check, and the download. The `aws` package holds the signed requests to S3, KMS, CodeCommit, and EC2. The `sigv4` package makes their Authorization header and imports Go's standard library alone. The `gpgv` package checks an upstream's OpenPGP signature with `gpg` and `gpgv`. The `githubrelease` package creates a GitHub release, records a commit's status, and takes the GitHub App's tokens. A changed exported name in one of the five takes a change in each repository that imports it.
