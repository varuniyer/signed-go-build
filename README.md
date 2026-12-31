# signed-go-build

<p><img src="docs/logo.svg" alt="The logo shows a file with a signature seal inside an update arrow." height="200"></p>

signed-go-build publishes a file that a CI job made to S3 under a KMS signature, and fetches it only while it is up to date. It uses Go's standard library alone.

## Quickstart

You need Go 1.27 or newer, AWS credentials, an S3 bucket, an `ECC_NIST_P256` KMS signing key, and a CodeCommit repository with a `main` branch.

1. Build the program from a clean checkout:
   ```
   go build -o /usr/local/bin/signed-go-build .
   ```
2. Publish a file that was built from a commit, and then fetch it:
   ```
   signed-go-build publish -region R -bucket B -key alias/KEY -name NAME -commit C -version go=V FILE
   signed-go-build fetch -region R -bucket B -key alias/KEY -name NAME -repository REPO -version go=V FILE
   ```
3. Run the checks, which also cover the commands in `ci/` and so need the checkouts that [CI](docs/ci.md#deploy-a-repositorys-ci) names:
   ```
   go run ./check
   ```

## Documentation

- The [CI](docs/ci.md) page explains the stack that builds, tests, and publishes a repository, and how to deploy it.
- The [GitHub releases](docs/github-releases.md) page explains how a release is numbered, what its notes hold, and how a commit's status is recorded.
- The [signed builds](docs/signed-builds.md) page explains the statement, what a fetch checks, and what the bucket holds.
